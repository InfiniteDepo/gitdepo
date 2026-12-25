// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package secret

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"path"
	"regexp"
	"strings"
	"sync"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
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

// ReferenceGrant says which secrets of a vault of a connection may be referenced where: OwnerID alone is an
// organization (or user) with all its projects and repositories, OwnerID and GroupID a project with its repositories,
// RepoID alone a repository. Nothing can be referenced without one.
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

// Covers tells if the grant allows references at scope s.
func (g *ReferenceGrant) Covers(s Scope) bool {
	switch {
	case g.RepoID != 0:
		return s.RepoID == g.RepoID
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
	cond := builder.Or(builder.Eq{"repo_id": s.RepoID}.And(builder.Neq{"repo_id": 0}), builder.Eq{"owner_id": s.OwnerID, "repo_id": 0}.And(builder.Neq{"owner_id": 0}))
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
// time it is resolved, since a grant can be revoked.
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
	if ref.Provider != ProviderAzureKeyVault || !ValidVaultSecretName(ref.Name) || !ValidVaultVersion(ref.Version) {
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
	return map[string]any{"provider": ref.Provider, "connection_id": ref.ConnectionID, "vault": ref.Vault, "vault_secret": ref.Name, "version": ref.Version}
}

// PendingReferences collects the references met while the secrets of a task are fetched, each under a placeholder
// value that is replaced once the reference is resolved, after the transaction that picked the task: no lock is held
// while an external store answers.
type PendingReferences struct {
	mu    sync.Mutex
	items map[string]*Secret
}

type pendingReferencesKey struct{}

// WithPendingReferences returns a context in which FetchActionSecrets and FetchEnvironmentSecrets give references
// as placeholders. Without it they refuse a reference.
func WithPendingReferences(ctx context.Context) (context.Context, *PendingReferences) {
	p := &PendingReferences{items: map[string]*Secret{}}
	return context.WithValue(ctx, pendingReferencesKey{}, p), p
}

// placeholder returns the placeholder of s, a random text that no stored value can know.
func (p *PendingReferences) placeholder(s *Secret) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	ph := "GITDEPO_SECRET_REFERENCE_" + hex.EncodeToString(b)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.items[ph] = s
	return ph
}

// In returns the placeholders that value holds, with the secret each stands for.
func (p *PendingReferences) In(value string) map[string]*Secret {
	if !strings.Contains(value, "GITDEPO_SECRET_REFERENCE_") {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	found := map[string]*Secret{}
	for ph, s := range p.items {
		if strings.Contains(value, ph) {
			found[ph] = s
		}
	}
	return found
}

// valueOf is the value of a fetched secret: its decrypted data, or the placeholder of its reference.
func valueOf(ctx context.Context, s *Secret) (string, error) {
	if s.Reference == nil {
		return s.GetDecryptedData()
	}
	p, _ := ctx.Value(pendingReferencesKey{}).(*PendingReferences)
	if p == nil {
		return "", ErrInvalidReference
	}
	return p.placeholder(s), nil
}
