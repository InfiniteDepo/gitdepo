// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package secret

import (
	"context"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// ProviderAzureKeyVault is the provider of a reference to an Azure Key Vault secret.
const ProviderAzureKeyVault = "azure_key_vault"

// Reference is what a secret row holds instead of a value: the external secret it is read from when a job
// starts. The value is never stored.
type Reference struct {
	Provider     string `json:"provider"`
	ConnectionID int64  `json:"connection_id"`
	Vault        string `json:"vault"`             // as normalized by NormalizeVault
	Name         string `json:"name"`              // the name in the vault
	Version      string `json:"version,omitempty"` // "" is the latest
	Type         string `json:"type,omitempty"`    // "" is TypeText
}

// The types of a reference: what a job gets of the vault's value.
const (
	TypeText             = "text"              // the value, as the secret (stored as "")
	TypeUsernamePassword = "username_password" // JSON {"username","password"}, as the secrets NAME_USERNAME and NAME_PASSWORD
	TypeSSHKey           = "ssh_key"           // a private key, only by download (a line break is added at its end)
	TypeFile             = "file"              // a file, only by download
)

// ErrInvalidUsernamePassword is a vault value of a username_password reference that isn't the JSON it must be.
var ErrInvalidUsernamePassword = util.NewInvalidArgumentErrorf(`the value is not a JSON object with "username" and "password"`)

// IsFile tells if the reference is delivered by download only, never in the secrets of a job.
func (ref *Reference) IsFile() bool { return ref.Type == TypeSSHKey || ref.Type == TypeFile }

// SplitUsernamePassword reads the value of a username_password reference. Its error never holds the value.
func SplitUsernamePassword(value string) (username, password string, err error) {
	var v struct {
		Username *string `json:"username"`
		Password *string `json:"password"`
	}
	if json.Unmarshal([]byte(value), &v) != nil || v.Username == nil || v.Password == nil {
		return "", "", ErrInvalidUsernamePassword
	}
	return *v.Username, *v.Password, nil
}

// AzureConnection is a service principal that site admins configure to read Azure Key Vault secrets. ClientSecret is
// encrypted with secret.EncryptSecret and never shown; empty means workload identity federation, where gitdepo signs
// its own client assertion.
type AzureConnection struct {
	ID           int64
	Name         string             `xorm:"VARCHAR(64) UNIQUE NOT NULL"`
	Cloud        string             `xorm:"VARCHAR(16) NOT NULL DEFAULT 'public'"`
	TenantID     string             `xorm:"VARCHAR(64) NOT NULL"`
	ClientID     string             `xorm:"VARCHAR(64) NOT NULL"`
	ClientSecret string             `xorm:"TEXT"`
	Vaults       []string           `xorm:"JSON TEXT"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created NOT NULL"`
	UpdatedUnix  timeutil.TimeStamp `xorm:"updated NOT NULL"`
}

// ReferenceGrant says which secrets of a vault of a connection may be referenced where, by the level of the secret
// that refers to them: OwnerID alone is the secrets of an organization (or user) and of its projects, OwnerID and
// GroupID those of a project, RepoID those of a repository (its environments' too), with the owner and project it had
// when the grant was made. A grant to an organization or a project allows no reference of a repository: who administers
// a repository makes and ticks its references, so only a grant to that repository lets them. Nothing can be referenced
// without one, and a grant allows nothing once its repository or project has moved to another owner.
type ReferenceGrant struct {
	ID            int64
	ConnectionID  int64              `xorm:"INDEX NOT NULL"`
	Vault         string             `xorm:"VARCHAR(255) NOT NULL"`
	SecretPattern string             `xorm:"VARCHAR(127) NOT NULL"` // an exact name, or a pattern with *
	OwnerID       int64              `xorm:"INDEX NOT NULL DEFAULT 0"`
	GroupID       int64              `xorm:"NOT NULL DEFAULT 0"`
	RepoID        int64              `xorm:"INDEX NOT NULL DEFAULT 0"`
	CreatedUnix   timeutil.TimeStamp `xorm:"created NOT NULL"`
}

// TableName names the table after the issue's model: secret_reference_grant.
func (ReferenceGrant) TableName() string { return "secret_reference_grant" }

func init() {
	db.RegisterModel(new(AzureConnection))
	db.RegisterModel(new(ReferenceGrant))
}

// Scope is where a secret applies, filled in for its level: an organization's secret {org, 0, 0}, a project's
// {org, project, 0}, a repository's {owner, project of the repository, repo}.
type Scope struct{ OwnerID, GroupID, RepoID int64 }

// Covers tells if the grant allows references of the level s.
func (g *ReferenceGrant) Covers(s Scope) bool {
	switch {
	case g.RepoID != 0:
		return s.RepoID == g.RepoID && s.OwnerID == g.OwnerID && s.GroupID == g.GroupID
	case s.RepoID != 0:
		return false
	case g.GroupID != 0:
		return s.OwnerID == g.OwnerID && s.GroupID == g.GroupID
	default:
		return g.OwnerID != 0 && s.OwnerID == g.OwnerID
	}
}

// Matches tells if the grant allows the vault secret name (Key Vault names are case-insensitive).
func (g *ReferenceGrant) Matches(vault, name string) bool {
	ok, err := path.Match(strings.ToLower(g.SecretPattern), strings.ToLower(name))
	return err == nil && ok && g.Vault == vault && ValidVaultSecretName(name)
}

var (
	vaultSecretNamePattern    = regexp.MustCompile(`^[0-9A-Za-z-]{1,127}$`)
	vaultSecretPatternPattern = regexp.MustCompile(`^[0-9A-Za-z*-]{1,127}$`)
	vaultVersionPattern       = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

	ErrInvalidReference = util.NewInvalidArgumentErrorf("invalid secret reference")
	ErrNoGrant          = util.NewPermissionDeniedErrorf("no grant allows this secret here")
)

// ValidVaultSecretName tells if name is a Key Vault secret name, safe in a URL path.
func ValidVaultSecretName(name string) bool { return vaultSecretNamePattern.MatchString(name) }

// ValidVaultSecretPattern tells if p is a grant's pattern: a Key Vault secret name that may hold *.
func ValidVaultSecretPattern(p string) bool { return vaultSecretPatternPattern.MatchString(p) }

// ValidVaultVersion tells if v is empty (latest) or a Key Vault secret version.
func ValidVaultVersion(v string) bool { return v == "" || vaultVersionPattern.MatchString(v) }

// FindGrantsCovering returns the grants that allow references at s.
func FindGrantsCovering(ctx context.Context, s Scope) ([]*ReferenceGrant, error) {
	if s.OwnerID == 0 {
		return nil, nil
	}
	cond := builder.Eq{"owner_id": s.OwnerID}.And(builder.Eq{"repo_id": 0}.Or(builder.Eq{"repo_id": s.RepoID}))
	var rows []*ReferenceGrant
	if err := db.GetEngine(ctx).Where(cond).OrderBy("id").Find(&rows); err != nil {
		return nil, err
	}
	grants := rows[:0]
	for _, g := range rows {
		if g.Covers(s) {
			grants = append(grants, g)
		}
	}
	return grants, nil
}

// CheckGrant returns ErrNoGrant unless a grant allows ref at s; it runs when the reference is made and again each
// time it is resolved, since a grant can be revoked (and an older reference may have one of another level only).
func CheckGrant(ctx context.Context, s Scope, ref *Reference) error {
	grants, err := FindGrantsCovering(ctx, s)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if g.ConnectionID == ref.ConnectionID && g.Matches(ref.Vault, ref.Name) {
			return nil
		}
	}
	return ErrNoGrant
}

// ScopeOf returns the scope of the secret's level, with the repository's owner and project as they are now.
func ScopeOf(ctx context.Context, s *Secret) (Scope, error) {
	if s.RepoID == 0 {
		return Scope{OwnerID: s.OwnerID, GroupID: s.GroupID}, nil
	}
	repo, err := repo_model.GetRepositoryByID(ctx, s.RepoID)
	if err != nil {
		return Scope{}, err
	}
	return Scope{OwnerID: repo.OwnerID, GroupID: repo.GroupID, RepoID: repo.ID}, nil
}

// InsertSecretReference creates a secret of a level (as InsertEncryptedSecret and InsertEncryptedEnvironmentSecret
// name them) that refers to an external secret. The grant is checked inside the transaction.
func InsertSecretReference(ctx context.Context, ownerID, groupID, repoID, environmentID int64, name string, ref *Reference) (*Secret, error) {
	if ref.Type == TypeText {
		ref.Type = ""
	}
	if ref.Provider != ProviderAzureKeyVault || !ValidVaultSecretName(ref.Name) || !ValidVaultVersion(ref.Version) ||
		!slices.Contains([]string{"", TypeUsernamePassword, TypeSSHKey, TypeFile}, ref.Type) ||
		ref.IsFile() && environmentID != 0 { // a download is not behind an environment's gate
		return nil, ErrInvalidReference
	}
	if ownerID != 0 && repoID != 0 {
		ownerID = 0
	}
	if repoID != 0 || ownerID == 0 || environmentID != 0 {
		groupID = 0
	}
	if ownerID == 0 && repoID == 0 {
		return nil, ErrInvalidReference
	}
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	s := &Secret{OwnerID: ownerID, GroupID: groupID, RepoID: repoID, EnvironmentID: environmentID, Name: strings.ToUpper(name), Reference: ref}
	return s, db.WithTx(ctx, func(ctx context.Context) error {
		if err := LockLevel(ctx, ownerID, groupID, repoID, environmentID); err != nil {
			return err
		}
		if err := CheckEnvironmentCount(ctx, "secret", ownerID, repoID, environmentID); err != nil {
			return err
		}
		scope, err := ScopeOf(ctx, s)
		if err != nil {
			return err
		}
		if err := CheckGrant(ctx, scope, ref); err != nil {
			return err
		}
		if err := db.Insert(ctx, s); err != nil {
			return err
		}
		actions := audit_model.LevelActions{Repo: "repo.actions_secret.created", Org: "org.actions_secret.created", Account: "account.actions_secret.created"}
		if environmentID != 0 {
			actions = audit_model.LevelActions{Repo: "repo.actions_env_secret.created", Org: "org.actions_env_secret.created"}
		}
		return recordSecret(ctx, actions, s, ref.AuditData())
	})
}

// AuditData is what the audit log records of a reference: where it points, never a value.
func (ref *Reference) AuditData() map[string]any {
	return map[string]any{"provider": ref.Provider, "connection_id": ref.ConnectionID, "vault": ref.Vault, "vault_secret": ref.Name, "version": ref.Version, "type": ref.Type}
}

// PendingReferences notes, while the secrets of a task are fetched in the transaction that picks it, whether any is a
// reference. A reference has no value there (no store is asked while a lock is held): the caller fetches the secrets
// again after the transaction, with a Resolver, and only those reach the runner.
type PendingReferences struct{ found atomic.Bool }

// Found tells if a reference was met.
func (p *PendingReferences) Found() bool { return p.found.Load() }

// Resolver gives the value of a reference.
type Resolver func(ctx context.Context, s *Secret) (string, error)

type (
	pendingReferencesKey struct{}
	resolverKey          struct{}
	namesKey             struct{}
	overriddenKey        struct{}
)

type referencedNames struct {
	names []string
	all   bool
}

// WithPendingReferences returns a context in which FetchActionSecrets and FetchEnvironmentSecrets give a reference an
// empty value and note it. Without it, or a Resolver, they refuse a reference.
func WithPendingReferences(ctx context.Context) (context.Context, *PendingReferences) {
	p := &PendingReferences{}
	return context.WithValue(ctx, pendingReferencesKey{}, p), p
}

// WithResolver returns a context in which FetchActionSecrets and FetchEnvironmentSecrets give a reference the value r
// reads, so that every expression (a reusable workflow's secrets: mapping too) sees the real value.
func WithResolver(ctx context.Context, r Resolver) context.Context {
	return context.WithValue(ctx, resolverKey{}, r)
}

// WithReferencedNames returns a context in which only the references of the named secrets (upper case) are fetched,
// unless all: the others are left out unresolved.
func WithReferencedNames(ctx context.Context, names []string, all bool) context.Context {
	return context.WithValue(ctx, namesKey{}, referencedNames{names, all})
}

// WithOverriddenNames returns a context in which FetchActionSecrets leaves out the secrets with these names (upper
// case), which the caller sets itself (those of the job's environment): a reference among them is not asked for.
func WithOverriddenNames(ctx context.Context, names []string) context.Context {
	return context.WithValue(ctx, overriddenKey{}, names)
}

// OverriddenNames returns the names WithOverriddenNames set.
func OverriddenNames(ctx context.Context) []string {
	names, _ := ctx.Value(overriddenKey{}).([]string)
	return names
}

// valueNames returns the names of what a job gets of the secret; a reference that is only downloaded gives none.
func (s *Secret) valueNames() []string {
	switch {
	case s.Reference == nil:
		return []string{s.Name}
	case s.Reference.IsFile():
		return nil
	case s.Reference.Type == TypeUsernamePassword:
		return []string{s.Name + "_USERNAME", s.Name + "_PASSWORD"}
	}
	return []string{s.Name}
}

// addValue adds the value of a fetched secret to secrets: its decrypted data, or what its reference gives. A
// reference the job doesn't name is left out, and so is one that is only delivered by download. A reference whose
// Resolver gives "" (not released to the job) is empty.
func addValue(ctx context.Context, secrets map[string]string, s *Secret) error {
	if s.Reference == nil {
		value, err := s.GetDecryptedData()
		if err != nil {
			return err
		}
		secrets[s.Name] = value
		return nil
	}
	names := s.valueNames()
	if len(names) == 0 {
		return nil
	}
	if n, ok := ctx.Value(namesKey{}).(referencedNames); ok && !n.all && !slices.ContainsFunc(names, func(name string) bool { return slices.Contains(n.names, name) }) {
		return nil
	}
	values := make([]string, len(names))
	if r, _ := ctx.Value(resolverKey{}).(Resolver); r != nil {
		value, err := r(ctx, s)
		if err != nil {
			return err
		}
		values[0] = value
		if len(names) == 2 && value != "" {
			if values[0], values[1], err = SplitUsernamePassword(value); err != nil {
				return err
			}
		}
	} else if p, _ := ctx.Value(pendingReferencesKey{}).(*PendingReferences); p != nil {
		p.found.Store(true)
	} else {
		return ErrInvalidReference
	}
	for i, name := range names {
		secrets[name] = values[i]
	}
	return nil
}
