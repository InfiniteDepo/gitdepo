// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package issue

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/issue/template"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/services/repopaths"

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

// TemplateFiles is what the head of the default branch of a repository has of the paths its issue and pull request
// templates and its issue config can be at, read with one operation for all of them (repopaths.Find). It lives for
// one request.
type TemplateFiles struct {
	ctx     context.Context
	repo    *repo_model.Repository
	gitRepo *git.Repository           // nil for one opened when it is read
	files   map[string]*git.PathFound // the single-file candidates it has, and the file asked for on top, by path
	folders []*git.PathFound          // the files of its template folders, in their order
	config  *git.PathFound            // its issue config, nil without one

	parsed    bool // the templates of the folders
	templates []*api.IssueTemplate
	invalid   map[string]error
}

// loadTemplateFiles reads the template files of repo, and with its own read the file extra (a path of the repo's own,
// "" for none) on top. It is nil for a repository without a default branch, or one that can't be read. A request
// reads the template files of a repository once.
func loadTemplateFiles(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, extra string) *TemplateFiles {
	if repo.IsEmpty {
		return nil
	}
	load := func() (*TemplateFiles, error) {
		q := git.PathQuery{Exts: []string{".md", ".yaml", ".yml"}, Limit: setting.UI.MaxDisplayFileSize}
		for _, dir := range templateDirCandidates {
			q.Groups = append(q.Groups, []string{dir})
		}
		configGroup := len(q.Groups)
		var configs []string
		for _, name := range templateConfigCandidates {
			configs = append(configs, name+".yaml", name+".yml")
		}
		q.Groups = append(q.Groups, configs)
		for _, name := range slices.Concat(IssueTemplateCandidates, PullRequestTemplateCandidates) {
			q.Groups = append(q.Groups, []string{name})
		}
		t := &TemplateFiles{ctx: ctx, repo: repo, gitRepo: gitRepo, files: map[string]*git.PathFound{}}
		for f, err := range repopaths.Find(ctx, repo, gitRepo, "", q, true) {
			switch {
			case err != nil:
				return nil, err
			case f.Group < configGroup:
				if f.InFolder {
					t.folders = append(t.folders, f)
				}
			case f.InFolder:
				// of a folder where a file is expected: nothing
			case f.Group == configGroup:
				t.config = f
			default:
				t.files[q.Groups[f.Group][0]] = f
			}
		}
		return t, nil
	}
	t, err := cache.GetWithContextCache(ctx, "issue_template_files", repo.ID, load)
	if err != nil {
		if !git.IsErrNotExist(err) {
			log.Error("Template files of %-v: %v", repo, err)
		}
		return nil
	}
	if extra != "" {
		with := *t
		with.files = maps.Clone(t.files)
		if f, err := repopaths.First(ctx, repo, gitRepo, "", setting.UI.MaxDisplayFileSize, extra); err == nil {
			with.files[extra] = f
		} else {
			delete(with.files, extra)
			if !git.IsErrNotExist(err) {
				log.Error("Template file %q of %-v: %v", extra, repo, err)
			}
		}
		return &with
	}
	return t
}

func (t *TemplateFiles) file(name string) *git.PathFound {
	if f := t.files[name]; f != nil {
		return f
	}
	clean := path.Clean(name)
	if f := t.files[clean]; f != nil {
		return f
	}
	for _, f := range t.folders {
		if f.Path == clean {
			return f
		}
	}
	return nil
}

// Has reports whether name is a file here: one of the paths templates can be at, or the one asked for on top.
func (t *TemplateFiles) Has(name string) bool {
	f := t.file(name)
	return f != nil && f.IsFile()
}

// Template parses out a valid template from the file name, see Has.
func (t *TemplateFiles) Template(name string) (*api.IssueTemplate, error) {
	f := t.file(name)
	if f == nil {
		return nil, fmt.Errorf("get entry for %q: %w", name, git.ErrNotExist{RelPath: name})
	}
	return parseTemplate(t.ctx, t.repo, t.gitRepo, f, name)
}

func parseTemplate(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, f *git.PathFound, name string) (*api.IssueTemplate, error) {
	if f.Size > setting.UI.MaxDisplayFileSize {
		return nil, fmt.Errorf("too large: %v > MaxDisplayFileSize", f.Size)
	}
	content, err := repopaths.Content(ctx, repo, gitRepo, f)
	if err != nil {
		return nil, fmt.Errorf("data async: %w", err)
	}
	return template.Unmarshal(name, content)
}

// OwnTemplate parses out a valid template from the file name on the default branch of repo. Only for the
// repository's own files: a fallback source is never read by a path a user gives.
func OwnTemplate(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, name string) (*api.IssueTemplate, error) {
	f, err := repopaths.First(ctx, repo, gitRepo, "", setting.UI.MaxDisplayFileSize, name)
	if err != nil {
		return nil, fmt.Errorf("get entry for %q: %w", name, err)
	}
	return parseTemplate(ctx, repo, gitRepo, f, name)
}

// TemplateSource returns the template files of the first template source for which has is true:
// the repo itself, then the owner's ".forgejo" repo, then [repository] DEFAULT_TEMPLATES_REPO.
// own reports whether they are the repo's own.
// Fallback files are read on the server: callers must only read fixed template paths from them.
func TemplateSource(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, has func(*TemplateFiles) bool) (files *TemplateFiles, own bool) {
	return templateSource(ctx, repo, gitRepo, "", has)
}

// templateSource is TemplateSource, with the file extra of the repo itself read on top.
func templateSource(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, extra string, has func(*TemplateFiles) bool) (files *TemplateFiles, own bool) {
	if gitRepo != nil {
		if t := loadTemplateFiles(ctx, repo, gitRepo, extra); t != nil && has(t) {
			return t, true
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
		if t := sourceFiles(ctx, src, has); t != nil {
			return t, false
		}
	}
	return nil, false
}

// ownerTemplatesRepo returns the owner's ".forgejo" repo of repo, or nil.
func ownerTemplatesRepo(ctx context.Context, repo *repo_model.Repository) *repo_model.Repository {
	r, _ := repo_model.GetRepositoryByName(ctx, repo.OwnerID, ".forgejo")
	return r
}

// sourceFiles returns the template files of the fallback source src if has is true for them, or nil.
func sourceFiles(ctx context.Context, src *repo_model.Repository, has func(*TemplateFiles) bool) *TemplateFiles {
	if t := loadTemplateFiles(ctx, src, nil, ""); t != nil && has(t) {
		return t
	}
	return nil
}

// PullRequestTemplateSource is TemplateSource for the pull request template. explicit is the file of the repo itself
// the caller names (?template=), "" for none: with one, the repo's own files are taken even without a template
// candidate. When the organization locks its pull request template (PullRequestTemplateLocked) and its ".forgejo"
// repo has one, that one is used and the repo's own files are ignored, so ?template= can't pick another file either.
func PullRequestTemplateSource(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, explicit string) (files *TemplateFiles, own bool) {
	if locked, err := PullRequestTemplateLocked(ctx, repo.OwnerID); err != nil {
		// fail closed: without the setting we can't tell whether the repository may use its own template
		log.Error("PullRequestTemplateLocked(%d): %v", repo.OwnerID, err)
		return nil, false
	} else if locked {
		if src := ownerTemplatesRepo(ctx, repo); src != nil && src.ID != repo.ID {
			if t := sourceFiles(ctx, src, (*TemplateFiles).HasPullRequestTemplate); t != nil {
				return t, false
			}
		}
	}
	return templateSource(ctx, repo, gitRepo, explicit, func(t *TemplateFiles) bool { return explicit != "" || t.HasPullRequestTemplate() })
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

// HasPullRequestTemplate reports whether the files have a pull request template.
func (t *TemplateFiles) HasPullRequestTemplate() bool {
	return slices.ContainsFunc(PullRequestTemplateCandidates, t.Has)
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

// Config loads the issue config file of the files, the default one without a file that can be read.
// It never returns a nil config.
func (t *TemplateFiles) Config() (api.IssueConfig, error) {
	if t.config == nil {
		return GetDefaultTemplateConfig(), nil
	}
	configContent, err := repopaths.Content(t.ctx, t.repo, t.gitRepo, t.config)
	if err != nil {
		log.Debug("Content: %v", err)
		return GetDefaultTemplateConfig(), nil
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
	files, _ := TemplateSource(ctx, repo, gitRepo, (*TemplateFiles).HasIssueTemplates)
	if files == nil {
		return nil, map[string]error{}
	}
	return files.Templates()
}

// HasIssueTemplates reports whether the files have issue templates, in a template directory or as a single file.
func (t *TemplateFiles) HasIssueTemplates() bool {
	if templates, errs := t.Templates(); len(templates)+len(errs) > 0 {
		return true
	}
	return slices.ContainsFunc(IssueTemplateCandidates, t.Has)
}

// Templates returns the valid templates of the template directories and the errors of their invalid files.
func (t *TemplateFiles) Templates() ([]*api.IssueTemplate, map[string]error) {
	if t.parsed {
		return t.templates, t.invalid
	}
	t.parsed, t.invalid = true, map[string]error{}
	for _, f := range t.folders {
		if !template.CouldBe(path.Base(f.Path)) {
			continue
		}
		if it, err := parseTemplate(t.ctx, t.repo, t.gitRepo, f, f.Path); err != nil {
			t.invalid[f.Path] = err
		} else {
			if !strings.HasPrefix(it.Ref, "refs/") { // Assume that the ref intended is always a branch - for tags users should use refs/tags/<ref>
				it.Ref = git.BranchPrefix + it.Ref
			}
			t.templates = append(t.templates, it)
		}
	}
	return t.templates, t.invalid
}

// GetTemplateConfigFromDefaultBranch returns the issue config for this repo, or of its fallback source.
// It never returns a nil config.
func GetTemplateConfigFromDefaultBranch(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository) (api.IssueConfig, error) {
	files, _ := TemplateSource(ctx, repo, gitRepo, func(t *TemplateFiles) bool { return t.config != nil })
	if files == nil || gitRepo == nil {
		return GetDefaultTemplateConfig(), nil
	}
	return files.Config()
}

func HasTemplatesOrContactLinks(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository) bool {
	ret, _ := GetTemplatesFromDefaultBranch(ctx, repo, gitRepo)
	if len(ret) > 0 {
		return true
	}

	issueConfig, _ := GetTemplateConfigFromDefaultBranch(ctx, repo, gitRepo)
	return len(issueConfig.ContactLinks) > 0
}
