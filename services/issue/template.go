// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"path"
	"slices"
	"strings"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/issue/template"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"

	"go.yaml.in/yaml/v3"
)

// templateDirCandidates issue templates directory
var templateDirCandidates = []string{
	"ISSUE_TEMPLATE",
	"issue_template",
	".forgejo/ISSUE_TEMPLATE",
	".forgejo/issue_template",
	".gitea/ISSUE_TEMPLATE",
	".gitea/issue_template",
	".github/ISSUE_TEMPLATE",
	".github/issue_template",
	".gitlab/ISSUE_TEMPLATE",
	".gitlab/issue_template",
	"docs/ISSUE_TEMPLATE",
	"docs/issue_template",
}

var templateConfigCandidates = []string{
	".forgejo/ISSUE_TEMPLATE/config",
	".forgejo/issue_template/config",
	".gitea/ISSUE_TEMPLATE/config",
	".gitea/issue_template/config",
	".github/ISSUE_TEMPLATE/config",
	".github/issue_template/config",
	"docs/ISSUE_TEMPLATE/config",
	"docs/issue_template/config",
}

// generateIssueTemplateLocations generates all the file paths where we
// look for an issue template, e.g. ".forgejo/ISSUE_TEMPLATE.md".
func generateIssueTemplateLocations() []string {
	var result []string
	prefixes := []string{"", ".forgejo/", ".gitea/", ".github/", "docs/"}
	filenames := []string{"ISSUE_TEMPLATE", "issue_template"}
	extensions := []string{".md", ".yaml", ".yml"}

	for _, prefix := range prefixes {
		for _, filename := range filenames {
			for _, extension := range extensions {
				result = append(result, prefix+filename+extension)
			}
		}
	}

	return result
}

// IssueTemplateCandidates are the single-file issue template paths.
var IssueTemplateCandidates = generateIssueTemplateLocations()

// IsTemplateDirFile reports whether name is a template file directly inside an issue template directory.
// path.Dir cleans name, so "ISSUE_TEMPLATE/../x.md" is rejected.
func IsTemplateDirFile(name string) bool {
	return slices.Contains(templateDirCandidates, path.Dir(name)) && template.CouldBe(path.Base(name))
}

// TemplateCommit returns the default-branch commit of the first template source for which has is true:
// the repo itself, then the owner's ".forgejo" repo, then [repository] DEFAULT_TEMPLATES_REPO.
// own reports whether the commit is the repo's own. closer must always be called once the commit is no longer used.
// Fallback files are read on the server: callers must only read fixed template paths from them.
func TemplateCommit(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, has func(*git.Commit) bool) (commit *git.Commit, own bool, closer func()) {
	if gitRepo != nil && !repo.IsEmpty {
		if c, err := gitRepo.GetBranchCommit(repo.DefaultBranch); err == nil && has(c) {
			return c, true, func() {}
		}
	}

	seen := map[int64]bool{repo.ID: true}
	for _, source := range []func() *repo_model.Repository{
		func() *repo_model.Repository { return ownerTemplatesRepo(ctx, repo) },
		func() *repo_model.Repository { return defaultTemplatesRepo(ctx) },
	} {
		src := source()
		if src == nil || seen[src.ID] {
			continue
		}
		seen[src.ID] = true
		if c, closer := sourceCommit(ctx, src, has); c != nil {
			return c, false, closer
		}
	}
	return nil, false, func() {}
}

// ownerTemplatesRepo returns the owner's ".forgejo" repo of repo, or nil.
func ownerTemplatesRepo(ctx context.Context, repo *repo_model.Repository) *repo_model.Repository {
	r, _ := repo_model.GetRepositoryByName(ctx, repo.OwnerID, ".forgejo")
	return r
}

// sourceCommit returns the default-branch commit of the fallback source src if has is true for it, or nil.
func sourceCommit(ctx context.Context, src *repo_model.Repository, has func(*git.Commit) bool) (*git.Commit, func()) {
	if src.IsEmpty {
		return nil, nil
	}
	srcGitRepo, err := gitrepo.OpenRepository(ctx, src)
	if err != nil {
		log.Error("OpenRepository(%s): %v", src.FullName(), err)
		return nil, nil
	}
	if c, err := srcGitRepo.GetBranchCommit(src.DefaultBranch); err == nil && has(c) {
		return c, func() { srcGitRepo.Close() }
	}
	srcGitRepo.Close()
	return nil, nil
}

// PullRequestTemplateCommit is TemplateCommit for the pull request template. explicit is true when the caller names a
// file of the repo itself (?template=): the repo's own commit is then taken even without a template candidate. When
// the organization locks its pull request template (PullRequestTemplateLocked) and its ".forgejo" repo has one, that
// one is used and the repo's own files are ignored, so ?template= can't pick another file either.
func PullRequestTemplateCommit(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, explicit bool) (commit *git.Commit, own bool, closer func()) {
	if locked, err := PullRequestTemplateLocked(ctx, repo.OwnerID); err != nil {
		// fail closed: without the setting we can't tell whether the repository may use its own template
		log.Error("PullRequestTemplateLocked(%d): %v", repo.OwnerID, err)
		return nil, false, func() {}
	} else if locked {
		if src := ownerTemplatesRepo(ctx, repo); src != nil && src.ID != repo.ID {
			if c, closer := sourceCommit(ctx, src, HasPullRequestTemplate); c != nil {
				return c, false, closer
			}
		}
	}
	return TemplateCommit(ctx, repo, gitRepo, func(c *git.Commit) bool { return explicit || HasPullRequestTemplate(c) })
}

// PullRequestTemplateCandidates are the paths of a pull request template, e.g. ".forgejo/PULL_REQUEST_TEMPLATE.md".
var PullRequestTemplateCandidates = func() []string {
	var result []string
	for _, prefix := range []string{"", ".forgejo/", ".gitea/", ".github/", "docs/"} {
		for _, filename := range []string{"PULL_REQUEST_TEMPLATE", "pull_request_template"} {
			for _, extension := range []string{".md", ".yaml", ".yml"} {
				result = append(result, prefix+filename+extension)
			}
		}
	}
	return result
}()

// HasPullRequestTemplate reports whether commit has a pull request template.
func HasPullRequestTemplate(commit *git.Commit) bool {
	return slices.ContainsFunc(PullRequestTemplateCandidates, func(name string) bool {
		ok, _ := commit.HasFile(name)
		return ok
	})
}

// OrgPullRequestTemplateLockedKey is the user setting of an organization that makes its repositories use the
// organization's pull request template even when they have their own.
const OrgPullRequestTemplateLockedKey = "repository.pull_request_template_locked"

// PullRequestTemplateLocked reports whether the owner (an organization) locks its pull request template.
func PullRequestTemplateLocked(ctx context.Context, ownerID int64) (bool, error) {
	v, err := user_model.GetUserSetting(ctx, ownerID, OrgPullRequestTemplateLockedKey)
	return v == "true", err
}

// SetPullRequestTemplateLocked stores whether org locks its pull request template and records a change in the
// audit log.
func SetPullRequestTemplateLocked(ctx context.Context, org *user_model.User, locked bool) error {
	if !org.IsOrganization() {
		return util.NewInvalidArgumentErrorf("%s is not an organization", org.Name)
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		// lock the organization row first, so that two saves at once can't both record a change
		if _, err := db.Exec(ctx, "UPDATE `user` SET id = id WHERE id = ?", org.ID); err != nil {
			return err
		}
		old, err := PullRequestTemplateLocked(ctx, org.ID)
		if err != nil || old == locked {
			return err
		}
		if locked {
			err = user_model.SetUserSetting(ctx, org.ID, OrgPullRequestTemplateLockedKey, "true")
		} else {
			err = user_model.DeleteUserSetting(ctx, org.ID, OrgPullRequestTemplateLockedKey)
		}
		if err != nil {
			return err
		}
		return user_model.RecordOrg(ctx, "org.pull_request_template_lock.changed", org,
			audit_model.Changes(map[string]any{"locked": old}, map[string]any{"locked": locked}))
	})
}

// defaultTemplatesRepo returns the DEFAULT_TEMPLATES_REPO if it is owned by a site admin user, so that no other user
// can supply templates to the whole instance. Organizations are never trusted: anyone can create one under a freed
// name and add a site admin to its Owners team without the admin's consent.
func defaultTemplatesRepo(ctx context.Context) *repo_model.Repository {
	name := setting.Repository.DefaultTemplatesRepo
	if name == "" {
		return nil
	}
	ownerName, repoName, _ := strings.Cut(name, "/")
	r, err := repo_model.GetRepositoryByOwnerAndName(ctx, ownerName, repoName)
	if err == nil {
		err = r.LoadOwner(ctx)
	}
	if err != nil {
		log.Warn("[repository] DEFAULT_TEMPLATES_REPO %q is ignored: %v", name, err)
		return nil
	}

	if !r.Owner.IsAdmin || r.Owner.IsOrganization() {
		log.Warn("[repository] DEFAULT_TEMPLATES_REPO %q is ignored: its owner is not a site admin user", name)
		return nil
	}
	return r
}

func GetDefaultTemplateConfig() api.IssueConfig {
	return api.IssueConfig{
		BlankIssuesEnabled: true,
		ContactLinks:       make([]api.IssueConfigContactLink, 0),
	}
}

// GetTemplateConfig loads the given issue config file.
// It never returns a nil config.
func GetTemplateConfig(gitRepo *git.Repository, path string, commit *git.Commit) (api.IssueConfig, error) {
	if gitRepo == nil {
		return GetDefaultTemplateConfig(), nil
	}

	treeEntry, err := commit.GetTreeEntryByPath(path)
	if err != nil {
		return GetDefaultTemplateConfig(), err
	}

	reader, err := treeEntry.Blob().DataAsync()
	if err != nil {
		log.Debug("DataAsync: %v", err)
		return GetDefaultTemplateConfig(), nil
	}

	defer reader.Close()

	configContent, err := io.ReadAll(reader)
	if err != nil {
		return GetDefaultTemplateConfig(), err
	}
	return ParseTemplateConfig(configContent)
}

// ParseTemplateConfig returns the issue config of the content of its file, the default one with an error for a
// content that isn't valid.
func ParseTemplateConfig(configContent []byte) (api.IssueConfig, error) {
	issueConfig := GetDefaultTemplateConfig()
	if err := yaml.Unmarshal(configContent, &issueConfig); err != nil {
		return GetDefaultTemplateConfig(), err
	}

	for pos, link := range issueConfig.ContactLinks {
		if link.Name == "" {
			return GetDefaultTemplateConfig(), fmt.Errorf("contact_link at position %d is missing name key", pos+1)
		}

		if link.URL == "" {
			return GetDefaultTemplateConfig(), fmt.Errorf("contact_link at position %d is missing url key", pos+1)
		}

		if link.About == "" {
			return GetDefaultTemplateConfig(), fmt.Errorf("contact_link at position %d is missing about key", pos+1)
		}

		if _, err := url.ParseRequestURI(link.URL); err != nil {
			return GetDefaultTemplateConfig(), fmt.Errorf("%s is not a valid URL", link.URL)
		}
	}

	return issueConfig, nil
}

// IsTemplateConfig returns if the given path is a issue config file.
func IsTemplateConfig(path string) bool {
	for _, configName := range templateConfigCandidates {
		if path == configName+".yaml" || path == configName+".yml" {
			return true
		}
	}
	return false
}

// GetTemplatesFromDefaultBranch checks for issue templates in the default branch of the repo or its fallback source,
// returns valid templates and the errors of invalid template files.
func GetTemplatesFromDefaultBranch(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository) ([]*api.IssueTemplate, map[string]error) {
	commit, _, closer := TemplateCommit(ctx, repo, gitRepo, HasIssueTemplates)
	defer closer()
	if commit == nil {
		return nil, map[string]error{}
	}
	return templatesFromCommit(commit)
}

// HasIssueTemplates reports whether commit has issue templates, in a template directory or as a single file.
func HasIssueTemplates(commit *git.Commit) bool {
	if templates, errs := templatesFromCommit(commit); len(templates)+len(errs) > 0 {
		return true
	}
	return slices.ContainsFunc(IssueTemplateCandidates, func(name string) bool {
		ok, _ := commit.HasFile(name)
		return ok
	})
}

func templatesFromCommit(commit *git.Commit) ([]*api.IssueTemplate, map[string]error) {
	var issueTemplates []*api.IssueTemplate
	invalidFiles := map[string]error{}
	for _, dirName := range templateDirCandidates {
		tree, err := commit.SubTree(dirName)
		if err != nil {
			log.Debug("get sub tree of %s: %v", dirName, err)
			continue
		}
		entries, err := tree.ListEntries()
		if err != nil {
			log.Debug("list entries in %s: %v", dirName, err)
			return issueTemplates, invalidFiles
		}
		for _, entry := range entries {
			if !template.CouldBe(entry.Name()) {
				continue
			}
			fullName := path.Join(dirName, entry.Name())
			if it, err := template.UnmarshalFromEntry(entry, dirName); err != nil {
				invalidFiles[fullName] = err
			} else {
				if !strings.HasPrefix(it.Ref, "refs/") { // Assume that the ref intended is always a branch - for tags users should use refs/tags/<ref>
					it.Ref = git.BranchPrefix + it.Ref
				}
				issueTemplates = append(issueTemplates, it)
			}
		}
	}
	return issueTemplates, invalidFiles
}

// GetTemplateConfigFromDefaultBranch returns the issue config for this repo, or of its fallback source.
// It never returns a nil config.
func GetTemplateConfigFromDefaultBranch(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository) (api.IssueConfig, error) {
	commit, _, closer := TemplateCommit(ctx, repo, gitRepo, func(c *git.Commit) bool { return templateConfigPath(c) != "" })
	defer closer()
	if commit == nil {
		return GetDefaultTemplateConfig(), nil
	}
	return GetTemplateConfig(gitRepo, templateConfigPath(commit), commit)
}

// templateConfigPath returns the path of the issue config file in commit, or "".
func templateConfigPath(commit *git.Commit) string {
	for _, configName := range templateConfigCandidates {
		for _, ext := range []string{".yaml", ".yml"} {
			if _, err := commit.GetTreeEntryByPath(configName + ext); err == nil {
				return configName + ext
			}
		}
	}
	return ""
}

func HasTemplatesOrContactLinks(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository) bool {
	ret, _ := GetTemplatesFromDefaultBranch(ctx, repo, gitRepo)
	if len(ret) > 0 {
		return true
	}

	issueConfig, _ := GetTemplateConfigFromDefaultBranch(ctx, repo, gitRepo)
	return len(issueConfig.ContactLinks) > 0
}
