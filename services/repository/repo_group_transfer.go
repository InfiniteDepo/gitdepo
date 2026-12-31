// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repository

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"

	"forgejo.org/models"
	asymkey_model "forgejo.org/models/asymkey"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	access_model "forgejo.org/models/perm/access"
	quota_model "forgejo.org/models/quota"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/util"
	notify_service "forgejo.org/services/notify"
	pull_service "forgejo.org/services/pull"

	"xorm.io/builder"
)

// Kinds of GroupTransferConflict: each one refuses the move until it is resolved.
const (
	GroupConflictNameTaken    = "name_taken"    // the new organization holds the project's name (or a redirect, or a directory)
	GroupConflictRepoBusy     = "repo_busy"     // a repository is being transferred, migrated or moved to other storage
	GroupConflictApprovalRule = "approval_rule" // an approval rule of a project or repository branch rule would be left without approvers
	GroupConflictReviewLabel  = "review_label"  // a value of a repository's review label would be left without voters
	GroupConflictQuota        = "quota"         // the new organization is over its repository size quota
	GroupConflictStorageTaken = "storage_taken" // a repository's folder on the project's new share exists (e.g. a kept old copy)
)

// ErrGroupTransferConflict refuses a project move that the preview lists conflicts for.
var ErrGroupTransferConflict = fmt.Errorf("%w: the project can't move until its conflicts are resolved", util.ErrInvalidArgument)

// GroupTransferConflict is one reason the project can't move. Name is the repository, or "rule/approval rule".
type GroupTransferConflict struct {
	Kind string
	Name string
}

// GroupTransferRule is a project branch rule whose allow-lists lose teams of the old organization, users who aren't
// members of the new one or access token identities: the rule only gets stricter.
type GroupTransferRule struct {
	RuleName     string
	DroppedTeams []string
	DroppedUsers []string
}

// GroupTransferPreview is what moving a project to another organization does, for the confirmation.
type GroupTransferPreview struct {
	Group *repo_model.RepoGroup
	From  *user_model.User
	To    *user_model.User
	// Repositories moves with the project, trashed ones included (full names in the old organization).
	Repositories []string
	// LinkedTeams are the old organization's teams linked to the project: the links are removed.
	LinkedTeams []string
	// Rules are the branch rules of the project whose allow-lists shrink and the repositories' own branch and tag rules that
	// lose teams of the old organization ("repository: rule", "repository: tags pattern").
	Rules []GroupTransferRule
	// RevokedTokens are the project's access tokens, revoked; DeletedRepoTokens the repositories' own tokens, deleted
	// ("repository: token"), as in a transfer.
	RevokedTokens     []string
	DeletedRepoTokens []string
	// RemovedCollaborators are collaborators who are members of the new organization ("repository: user"), as in a
	// transfer.
	RemovedCollaborators []string
	// NewShare is the project's share in the new organization, "" when it keeps its share (the storage provider places
	// shares independently of organizations). StorageMoves are the repositories whose git data is then copied there,
	// in the background after the move, a few at a time (see repomove.Dispatch).
	NewShare     string
	StorageMoves []string
	// OldOrg counts what the old organization defines for all its repositories, which stops applying to these.
	OldOrg map[string]int64
	// Moved counts what the project owns and takes along.
	Moved     map[string]int64
	Conflicts []GroupTransferConflict
}

// groupTransferPlan is the preview plus what the move writes.
type groupTransferPlan struct {
	GroupTransferPreview
	repos []*repo_model.Repository
	moves []*repo_model.Repository            // the repositories in StorageMoves
	rules []*git_model.ProtectedBranch        // project rules, lists already filtered
	appr  map[int64][]*git_model.ApprovalRule // by rule ID, lists already filtered; only changed ones
}

// checkGroupTransfer checks who may move the project where: a site admin, to another organization, neither archived.
func checkGroupTransfer(ctx context.Context, doer *user_model.User, group *repo_model.RepoGroup, newOrg *user_model.User) (*user_model.User, error) {
	if !doer.IsAdmin {
		return nil, util.ErrPermissionDenied
	}
	if !newOrg.IsOrganization() {
		return nil, util.NewInvalidArgumentErrorf("a project can only move to an organization")
	}
	if newOrg.ID == group.OwnerID {
		return nil, util.NewInvalidArgumentErrorf("the project is in that organization already")
	}
	oldOrg, err := user_model.GetUserByID(ctx, group.OwnerID)
	if err != nil {
		return nil, err
	}
	for _, org := range []*user_model.User{oldOrg, newOrg} {
		if org.IsArchived {
			return nil, organization.ErrOrgArchived{Name: org.Name}
		}
	}
	return oldOrg, nil
}

// PreviewRepoGroupTransfer lists what TransferRepoGroup would do, and what refuses it, without changing anything.
func PreviewRepoGroupTransfer(ctx context.Context, doer *user_model.User, group *repo_model.RepoGroup, newOrg *user_model.User) (*GroupTransferPreview, error) {
	oldOrg, err := checkGroupTransfer(ctx, doer, group, newOrg)
	if err != nil {
		return nil, err
	}
	plan, err := planGroupTransfer(ctx, group, oldOrg, newOrg)
	if err != nil {
		return nil, err
	}
	return &plan.GroupTransferPreview, nil
}

func planGroupTransfer(ctx context.Context, group *repo_model.RepoGroup, oldOrg, newOrg *user_model.User) (*groupTransferPlan, error) {
	p := &groupTransferPlan{GroupTransferPreview: GroupTransferPreview{Group: group, From: oldOrg, To: newOrg}, appr: map[int64][]*git_model.ApprovalRule{}}
	e := db.GetEngine(ctx)

	// the name in the new organization: a claim, a redirect of another project or root repository, a directory
	if has, err := e.Where("owner_id = ? AND lower_name = ?", newOrg.ID, group.LowerName).Exist(new(repo_model.RepoGroupNameClaim)); err != nil {
		return nil, err
	} else if !has {
		if has, err = e.Where("owner_id = ? AND group_id = 0 AND lower_name = ?", newOrg.ID, group.LowerName).Exist(new(repo_model.Redirect)); err == nil && !has {
			has, err = e.Where("owner_id = ? AND lower_name = ? AND redirect_group_id <> ?", newOrg.ID, group.LowerName, group.ID).Exist(new(repo_model.RepoGroupRedirect))
		}
		if err == nil && !has {
			has, err = util.IsExist(repo_model.GroupPath(newOrg.Name, group.Name))
		}
		if err != nil {
			return nil, err
		} else if has {
			p.Conflicts = append(p.Conflicts, GroupTransferConflict{Kind: GroupConflictNameTaken, Name: group.Name})
		}
	} else {
		p.Conflicts = append(p.Conflicts, GroupTransferConflict{Kind: GroupConflictNameTaken, Name: group.Name})
	}

	// as for a transfer: the new organization must be within its quota for repositories
	if ok, err := quota_model.EvaluateForUser(ctx, newOrg.ID, quota_model.LimitSubjectSizeReposAll); err != nil {
		return nil, err
	} else if !ok {
		p.Conflicts = append(p.Conflicts, GroupTransferConflict{Kind: GroupConflictQuota, Name: newOrg.Name})
	}

	if err := e.Where("owner_id = ? AND group_id = ?", oldOrg.ID, group.ID).OrderBy("lower_name").Find(&p.repos); err != nil {
		return nil, err
	}
	if repostorage.ProjectShareFollowsOwner() {
		p.NewShare = fmt.Sprintf("p-%d-o%d", group.ID, newOrg.ID)
	}
	repoIDs := make([]int64, 0, len(p.repos))
	for _, repo := range p.repos {
		repo.Owner = oldOrg
		repoIDs = append(repoIDs, repo.ID)
		p.Repositories = append(p.Repositories, repo.FullName())
		busy := models.TestRepositoryReadyForTransfer(repo.Status) != nil
		if !busy {
			var err error
			if busy, err = repo_model.HasActiveRepoMove(ctx, repo.ID); err != nil {
				return nil, err
			}
		}
		if busy {
			p.Conflicts = append(p.Conflicts, GroupTransferConflict{Kind: GroupConflictRepoBusy, Name: repo.FullName()})
		}
		// the repository's own rules lose the old organization's teams, as in a transfer
		drop, err := git_model.PlanDropForeignTeams(ctx, repo.ID, newOrg.ID)
		if err != nil {
			return nil, err
		}
		for _, lost := range drop.LostApprovers {
			p.Conflicts = append(p.Conflicts, GroupTransferConflict{Kind: GroupConflictApprovalRule, Name: repo.FullName() + ": " + lost})
		}
		labelDrop, err := issues_model.PlanDropForeignReviewLabelTeams(ctx, repo.ID, newOrg.ID)
		if err != nil {
			return nil, err
		}
		for _, lost := range labelDrop.LostVoters {
			p.Conflicts = append(p.Conflicts, GroupTransferConflict{Kind: GroupConflictReviewLabel, Name: repo.FullName() + ": " + lost})
		}
		for _, r := range drop.Rules {
			change := GroupTransferRule{RuleName: repo.FullName() + ": " + r.RuleName}
			if r.Kind == "tag" {
				change.RuleName = repo.FullName() + ": tags " + r.RuleName
			}
			if change.DroppedTeams, err = teamNames(ctx, r.DroppedTeams); err != nil {
				return nil, err
			}
			p.Rules = append(p.Rules, change)
		}
		// a trashed repository can't be moved: its data stays where it is, still reachable through its location; a
		// legacy one is under the repository root, which no provider places by organization
		if p.NewShare != "" && !repo.IsTrashed() && !repo.IsLegacyStorage() && repo.StorageShare != p.NewShare {
			p.moves = append(p.moves, repo)
			p.StorageMoves = append(p.StorageMoves, repo.FullName())
			if has, err := util.IsExist(storageMoveTarget(p.NewShare, repo).TargetPath()); err != nil {
				return nil, err
			} else if has {
				p.Conflicts = append(p.Conflicts, GroupTransferConflict{Kind: GroupConflictStorageTaken, Name: repo.FullName()})
			}
		}
		collaborators, err := repo_model.GetCollaborators(ctx, repo.ID, db.ListOptions{})
		if err != nil {
			return nil, err
		}
		for _, c := range collaborators {
			if isMember, err := organization.IsOrganizationMember(ctx, newOrg.ID, c.ID); err != nil {
				return nil, err
			} else if isMember {
				p.RemovedCollaborators = append(p.RemovedCollaborators, repo.FullName()+": "+c.Name)
			}
		}
	}

	var linked []*organization.Team
	if err := e.Where("id IN (SELECT team_id FROM team_group WHERE group_id = ?)", group.ID).OrderBy("lower_name").Find(&linked); err != nil {
		return nil, err
	}
	for _, t := range linked {
		p.LinkedTeams = append(p.LinkedTeams, t.Name)
	}

	if err := planGroupTransferRules(ctx, p, oldOrg, newOrg); err != nil {
		return nil, err
	}

	var tokens []*auth_model.AccessToken
	if err := e.Where(auth_model.FindOwnedAccessTokensOptions{OwnerType: auth_model.AccessTokenOwnerProject, OwnerID: oldOrg.ID, GroupID: group.ID}.ToConds()).
		OrderBy("name, id").Find(&tokens); err != nil {
		return nil, err
	}
	for _, t := range tokens {
		p.RevokedTokens = append(p.RevokedTokens, t.Name)
	}
	if len(repoIDs) > 0 {
		var repoTokens []*auth_model.AccessToken
		if err := e.Where(builder.Eq{"owner_type": auth_model.AccessTokenOwnerRepo, "revoked_unix": 0}.And(builder.In("owner_id", repoIDs))).
			OrderBy("name, id").Find(&repoTokens); err != nil {
			return nil, err
		}
		for _, t := range repoTokens {
			name := ""
			if i := slices.Index(repoIDs, t.OwnerID); i >= 0 {
				name = p.repos[i].FullName()
			}
			p.DeletedRepoTokens = append(p.DeletedRepoTokens, name+": "+t.Name)
		}
	}

	scope := builder.Eq{"owner_id": oldOrg.ID, "group_id": group.ID}
	orgOwn := builder.Eq{"owner_id": oldOrg.ID, "group_id": 0, "repo_id": 0}
	var err error
	if p.Moved, err = countRows(ctx, []countQuery{
		{"branch_rules", "protected_branch", builder.Eq{"repo_id": 0, "org_id": oldOrg.ID, "group_id": group.ID}},
		{"webhooks", "webhook", scope},
		{"secrets", "secret", scope},
		{"variables", "action_variable", scope},
		{"deploy_keys", "org_deploy_key", builder.Eq{"org_id": oldOrg.ID, "group_id": group.ID}},
	}); err != nil {
		return nil, err
	}
	if p.OldOrg, err = countRows(ctx, []countQuery{
		{"branch_rules", "protected_branch", builder.Eq{"repo_id": 0, "org_id": oldOrg.ID, "group_id": 0}},
		{"deploy_keys", "org_deploy_key", builder.Eq{"org_id": oldOrg.ID, "group_id": 0}},
		{"environments", "action_environment", builder.Eq{"owner_id": oldOrg.ID, "repo_id": 0}},
		{"secrets", "secret", orgOwn},
		{"variables", "action_variable", orgOwn},
		{"access_tokens", "access_token", builder.Eq{"owner_type": auth_model.AccessTokenOwnerOrg, "owner_id": oldOrg.ID, "revoked_unix": 0}},
		{"teams", "team", builder.Eq{"org_id": oldOrg.ID}},
	}); err != nil {
		return nil, err
	}
	return p, nil
}

type countQuery struct {
	name, table string
	cond        builder.Cond
}

func countRows(ctx context.Context, queries []countQuery) (map[string]int64, error) {
	counts := make(map[string]int64, len(queries))
	for _, q := range queries {
		n, err := db.GetEngine(ctx).Table(q.table).Where(q.cond).Count()
		if err != nil {
			return nil, err
		}
		counts[q.name] = n
	}
	return counts, nil
}

// planGroupTransferRules filters the allow-lists of the project's branch rules and their approval rules for the new
// organization: no team of the old one, no user who isn't a member of the new one, no access token identity (the
// project's tokens are revoked). An approval rule that had approvers and would have none is a conflict: an empty
// approval rule counts every approver, so emptying it would weaken it.
func planGroupTransferRules(ctx context.Context, p *groupTransferPlan, oldOrg, newOrg *user_model.User) error {
	rules, err := git_model.FindOrgProtectedBranchRules(ctx, oldOrg.ID, p.Group.ID)
	if err != nil {
		return err
	}
	members := map[int64]bool{}
	keep := func(uid int64) (bool, error) {
		if uid <= 0 {
			return false, nil
		}
		if is, ok := members[uid]; ok {
			return is, nil
		}
		is, err := organization.IsOrganizationMember(ctx, newOrg.ID, uid)
		members[uid] = is
		return is, err
	}
	for _, rule := range rules {
		var droppedUsers, droppedTeams []int64
		filter := func(lists ...*[]int64) error {
			for _, list := range lists {
				kept := (*list)[:0:0]
				for _, uid := range *list {
					if ok, err := keep(uid); err != nil {
						return err
					} else if ok {
						kept = append(kept, uid)
					} else if !slices.Contains(droppedUsers, uid) {
						droppedUsers = append(droppedUsers, uid)
					}
				}
				*list = kept
			}
			return nil
		}
		dropTeams := func(lists ...*[]int64) {
			for _, list := range lists {
				for _, id := range *list {
					if !slices.Contains(droppedTeams, id) {
						droppedTeams = append(droppedTeams, id)
					}
				}
				*list = nil
			}
		}
		if err := filter(&rule.WhitelistUserIDs, &rule.MergeWhitelistUserIDs, &rule.ApprovalsWhitelistUserIDs,
			&rule.DeleteAllowlistUserIDs, &rule.ForcePushAllowlistUserIDs); err != nil {
			return err
		}
		dropTeams(&rule.WhitelistTeamIDs, &rule.MergeWhitelistTeamIDs, &rule.ApprovalsWhitelistTeamIDs,
			&rule.DeleteAllowlistTeamIDs, &rule.ForcePushAllowlistTeamIDs)
		approvals, err := git_model.GetApprovalRules(ctx, rule.ID)
		if err != nil {
			return err
		}
		for _, ar := range approvals {
			had := ar.HasApprovers()
			nUsers, nTeams := len(ar.UserIDs), len(ar.TeamIDs)
			if err := filter(&ar.UserIDs); err != nil {
				return err
			}
			dropTeams(&ar.TeamIDs)
			if had && !ar.HasApprovers() {
				p.Conflicts = append(p.Conflicts, GroupTransferConflict{Kind: GroupConflictApprovalRule, Name: rule.RuleName + "/" + ar.Name})
			}
			if len(ar.UserIDs) != nUsers || len(ar.TeamIDs) != nTeams {
				p.appr[rule.ID] = append(p.appr[rule.ID], ar)
			}
		}
		p.rules = append(p.rules, rule)
		if len(droppedUsers) == 0 && len(droppedTeams) == 0 {
			continue
		}
		change := GroupTransferRule{RuleName: rule.RuleName}
		if change.DroppedUsers, err = userNames(ctx, droppedUsers); err != nil {
			return err
		}
		if change.DroppedTeams, err = teamNames(ctx, droppedTeams); err != nil {
			return err
		}
		p.Rules = append(p.Rules, change)
	}
	return nil
}

// teamNames returns the names of the teams, sorted; a deleted team has none.
func teamNames(ctx context.Context, ids []int64) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var teams []*organization.Team
	if err := db.GetEngine(ctx).In("id", ids).OrderBy("lower_name").Find(&teams); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(teams))
	for _, t := range teams {
		names = append(names, t.Name)
	}
	return names, nil
}

// userNames returns the names of the users, token identities and ghosts included, sorted.
func userNames(ctx context.Context, ids []int64) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	users, err := user_model.GetUsersByIDsWithBots(ctx, ids)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(users))
	for _, u := range users {
		names = append(names, u.Name)
	}
	slices.Sort(names)
	return names, nil
}

// TransferRepoGroup moves the project with everything it owns to the organization newOrg: its repositories (trashed
// ones included), branch rules, webhooks, Actions secrets and variables and deploy keys. Only a site admin may. The
// old organization's teams, rules, keys, environments, secrets and variables stop applying, the links of its teams
// to the project are removed, the project's access tokens are revoked and the repositories' own tokens deleted; the
// project's old path redirects to it. Everything in the database changes in one transaction, under the working locks
// of the project and of every repository; a legacy-layout project directory is renamed inside it and back if it
// fails. Nothing moves while the preview lists a conflict (ErrGroupTransferConflict). It returns how many storage moves
// it queued.
func TransferRepoGroup(ctx context.Context, doer *user_model.User, group *repo_model.RepoGroup, newOrg *user_model.User) (int, error) {
	// the new organization gets the project's settings and secrets: only a person's own act, as a transfer
	if err := audit_model.CheckOwnAct(ctx); err != nil {
		return 0, err
	}
	oldOrg, err := checkGroupTransfer(ctx, doer, group, newOrg)
	if err != nil {
		return 0, err
	}

	// the project's lock first, then its repositories' by ascending ID, the order of lockRepo
	ctx, release, err := lockWorking(ctx, groupLockKey(group.ID))
	if err != nil {
		return 0, err
	}
	defer release()
	var repoIDs []int64
	if err := db.GetEngine(ctx).Table("repository").Where("owner_id = ? AND group_id = ?", oldOrg.ID, group.ID).
		OrderBy("id").Cols("id").Find(&repoIDs); err != nil {
		return 0, err
	}
	for _, id := range repoIDs {
		var release globallock.ReleaseFunc
		if ctx, release, err = lockWorking(ctx, fmt.Sprint(id)); err != nil {
			return 0, err
		}
		defer release()
	}

	var plan *groupTransferPlan
	var oldDir, newDir string
	movedDir := false
	err = db.WithTx(ctx, func(ctx context.Context) error {
		locked, err := repo_model.LockRepoGroup(ctx, oldOrg.ID, group.ID)
		if err != nil {
			return err
		}
		// the names as they are now, not as loaded before the locks: a rename of either organization waits for this
		// transaction (row lock), and the project's name comes from its locked row
		if _, err := db.Exec(ctx, "UPDATE `user` SET lower_name = lower_name WHERE id IN (?, ?)", oldOrg.ID, newOrg.ID); err != nil {
			return err
		}
		from, err := user_model.GetUserByID(ctx, oldOrg.ID)
		if err != nil {
			return err
		}
		to, err := user_model.GetUserByID(ctx, newOrg.ID)
		if err != nil {
			return err
		}
		for _, org := range []*user_model.User{from, to} {
			if org.IsArchived {
				return organization.ErrOrgArchived{Name: org.Name}
			}
		}
		oldDir, newDir = repo_model.GroupPath(from.Name, locked.Name), repo_model.GroupPath(to.Name, locked.Name)
		if plan, err = planGroupTransfer(ctx, locked, from, to); err != nil {
			return err
		}
		if len(plan.Conflicts) > 0 {
			return ErrGroupTransferConflict
		}
		if !slices.Equal(repoIDs, sortedIDs(plan.repos)) { // a repository moved in or out before the project was locked
			return ErrRepoMoved
		}
		if err := moveGroupTransferRows(ctx, doer, plan); err != nil {
			return err
		}
		// a legacy project directory follows the new name of its organization
		if isExist, err := util.IsExist(oldDir); err != nil {
			return err
		} else if isExist {
			if err := os.MkdirAll(user_model.UserPath(plan.To.Name), os.ModePerm); err != nil {
				return err
			}
			if err := util.Rename(oldDir, newDir); err != nil {
				return fmt.Errorf("rename project directory: %w", err)
			}
			movedDir = true
		}
		return nil
	})
	if err != nil {
		if movedDir {
			moveDirsBack(newDir, oldDir)
		}
		return 0, err
	}
	group.OwnerID, group.Name, group.LowerName = plan.To.ID, plan.Group.Name, plan.Group.LowerName

	oldPlace := path.Join(plan.From.Name, plan.Group.Name)
	for _, repo := range plan.repos {
		git.PurgePackCache(repo.ID) // its packs are keyed by the old directory
		if repo.IsTrashed() {
			continue
		}
		notify_service.TransferRepository(ctx, doer, repo, oldPlace)
		// the old organization's branch rules stop applying: their protected files are stored per pull request
		if err := pull_service.CheckPRsForRepo(ctx, repo.ID); err != nil {
			log.Error("CheckPRsForRepo: %v", err)
		}
	}
	return len(plan.moves), nil
}

// storageMoveTarget is the move of repo's git data to share, as the project's move queues it.
func storageMoveTarget(share string, repo *repo_model.Repository) *repo_model.RepoMove {
	return &repo_model.RepoMove{
		RepoID: repo.ID, GroupID: repo.GroupID,
		SourceShare: repo.StorageShare, SourceFolder: repo.StorageFolder,
		TargetShare: share, TargetFolder: strconv.FormatInt(repo.ID, 10) + ".git",
	}
}

func sortedIDs(repos []*repo_model.Repository) []int64 {
	ids := make([]int64, 0, len(repos))
	for _, repo := range repos {
		ids = append(ids, repo.ID)
	}
	slices.Sort(ids)
	return ids
}

// moveGroupTransferRows writes the move planned in p, in the transaction of ctx.
func moveGroupTransferRows(ctx context.Context, doer *user_model.User, p *groupTransferPlan) error {
	group, oldOrg, newOrg := p.Group, p.From, p.To
	e := db.GetEngine(ctx)

	// the old organization's deploy keys that covered each repository, before the project's own keys move
	oldKeys := make(map[int64][]*asymkey_model.OrgDeployKey, len(p.repos))
	for _, repo := range p.repos {
		keys, err := asymkey_model.FindOrgDeployKeysCoveringRepo(ctx, repo)
		if err != nil {
			return err
		}
		oldKeys[repo.ID] = slices.DeleteFunc(keys, func(k *asymkey_model.OrgDeployKey) bool { return k.GroupID != 0 })
	}

	// the project's grants to reference a vault (its own and its repositories') are deleted by the move: counted for the entry
	grants, err := db.GetEngine(ctx).Table("secret_reference_grant").Where(builder.Eq{"owner_id": oldOrg.ID, "group_id": group.ID}).Count()
	if err != nil {
		return err
	}
	// and so are the ticks of the project's own references: the new organization's owners never gave them
	ticks, err := db.GetEngine(ctx).Where(builder.In("secret_id", builder.Select("id").From("secret").
		Where(builder.Eq{"owner_id": oldOrg.ID, "group_id": group.ID, "repo_id": 0}))).Delete(new(secret_model.ReferenceTick))
	if err != nil {
		return err
	}
	if err := repo_model.MoveRepoGroupOwner(ctx, group, oldOrg, newOrg); err != nil {
		return err
	}
	if _, err := db.Exec(ctx, "UPDATE `org_deploy_key` SET org_id = ? WHERE org_id = ? AND group_id = ?", newOrg.ID, oldOrg.ID, group.ID); err != nil {
		return err
	}
	oldShare := group.StorageShare()
	if p.NewShare != "" {
		// new repositories of the project go to the new share at once; the existing ones follow by the moves below
		if _, err := db.Exec(ctx, "UPDATE `repo_group` SET share = ? WHERE id = ?", p.NewShare, group.ID); err != nil {
			return err
		}
	}
	for _, rule := range p.rules {
		rule.OrgID = newOrg.ID
		if _, err := e.ID(rule.ID).Cols("org_id",
			"whitelist_user_i_ds", "merge_whitelist_user_i_ds", "approvals_whitelist_user_i_ds", "delete_allowlist_user_i_ds", "force_push_allowlist_user_i_ds",
			"whitelist_team_i_ds", "merge_whitelist_team_i_ds", "approvals_whitelist_team_i_ds", "delete_allowlist_team_i_ds", "force_push_allowlist_team_i_ds",
		).Update(rule); err != nil {
			return err
		}
		for _, ar := range p.appr[rule.ID] {
			if _, err := e.ID(ar.ID).Cols("user_i_ds", "team_i_ds").Update(ar); err != nil {
				return err
			}
		}
	}
	// the project's tokens were created in the old organization: revoked, each recorded
	var tokens []*auth_model.AccessToken
	opts := auth_model.FindOwnedAccessTokensOptions{OwnerType: auth_model.AccessTokenOwnerProject, OwnerID: oldOrg.ID, GroupID: group.ID}
	if err := e.Where(opts.ToConds()).Find(&tokens); err != nil {
		return err
	}
	for _, t := range tokens {
		if err := auth_model.DeleteOwnedAccessToken(ctx, opts, t.ID, doer.ID); err != nil {
			return err
		}
	}
	unlinked, err := e.Where("group_id = ?", group.ID).Delete(new(organization.TeamGroup))
	if err != nil {
		return err
	}

	for _, repo := range p.repos {
		before := map[string]any{"owner_id": oldOrg.ID, "owner_name": oldOrg.Name, "group_id": group.ID, "group_name": group.Name}
		counts, err := transferCounts(ctx, repo, oldOrg)
		if err != nil {
			return err
		}
		repo.OwnerID, repo.Owner, repo.OwnerName = newOrg.ID, newOrg, newOrg.Name
		repo.FollowNames()
		if err := repo_model.UpdateRepositoryCols(ctx, repo, "owner_id", "owner_name", "storage_folder"); err != nil {
			return err
		}
		trashed := repo.IsTrashed()
		if trashed { // taken off its owner and teams already when trashed: what the move takes off is put back first
			if err := organization.AddTeamRepoCounts(ctx, repo.ID, 1); err != nil {
				return err
			}
			if _, err := db.Exec(ctx, "UPDATE `user` SET num_repos=num_repos+1 WHERE id=?", oldOrg.ID); err != nil {
				return err
			}
			if _, err := db.Exec(ctx, "UPDATE `user` SET num_repos=num_repos-1 WHERE id=?", newOrg.ID); err != nil {
				return err
			}
		}
		if err := moveRepoToOwner(ctx, repo, oldOrg, newOrg, oldKeys[repo.ID], counts); err != nil {
			return err
		}
		if trashed { // and what it puts on the new owner's teams is taken off again
			if err := organization.AddTeamRepoCounts(ctx, repo.ID, -1); err != nil {
				return err
			}
		}
		// the old organization's members lose what its teams gave them, also when the new one has no team that
		// includes every repository (AddRepository recalculates only then)
		if err := access_model.RecalculateAccesses(ctx, repo); err != nil {
			return err
		}
		if err := audit_model.Record(ctx, audit_model.Event{
			Action: "repo.repository.transferred", Result: audit_model.ResultSuccess, RepoID: repo.ID, OwnerID: oldOrg.ID, GroupID: group.ID,
			TargetType: "repo", TargetID: repo.ID, TargetName: path.Join(oldOrg.Name, group.Name, repo.Name), Data: map[string]any{
				"before": before, "after": map[string]any{"owner_id": newOrg.ID, "owner_name": newOrg.Name, "group_id": group.ID, "group_name": group.Name},
				"counts": counts,
			},
		}); err != nil {
			return err
		}
	}

	// the git data follows to the new share in the background: a move per repository, waiting for a slot
	for _, repo := range p.moves {
		m := storageMoveTarget(p.NewShare, repo)
		m.DoerID = doer.ID
		if err := repo_model.InsertRepoMove(ctx, m); err != nil {
			return err
		}
		if err := repo_model.RecordRepo(ctx, "repo.storage.move_started", repo, map[string]any{
			"move_id": m.ID, "from_share": m.SourceShare, "to_share": m.TargetShare,
		}); err != nil {
			return err
		}
	}

	counts := map[string]int64{"repos": int64(len(p.repos)), "teams_unlinked": unlinked, "access_tokens_revoked": int64(len(tokens)), "storage_moves": int64(len(p.moves)), "secret_reference_grants_deleted": grants, "secret_reference_ticks_deleted": ticks}
	maps.Copy(counts, p.Moved)
	before := map[string]any{"owner_id": oldOrg.ID, "owner_name": oldOrg.Name}
	after := map[string]any{"owner_id": newOrg.ID, "owner_name": newOrg.Name}
	if p.NewShare != "" {
		before["share"], after["share"] = oldShare, p.NewShare
	}
	// recorded in both organizations, so each one's audit log shows the project leaving or arriving
	for _, ownerID := range []int64{oldOrg.ID, newOrg.ID} {
		if err := repo_model.RecordProject(ctx, "org.project.transferred", &repo_model.RepoGroup{ID: group.ID, OwnerID: ownerID, Name: group.Name}, map[string]any{
			"before": before, "after": after, "counts": counts,
		}); err != nil {
			return err
		}
	}
	return nil
}

// IsErrGroupTransferConflict reports whether err is ErrGroupTransferConflict.
func IsErrGroupTransferConflict(err error) bool {
	return errors.Is(err, ErrGroupTransferConflict)
}
