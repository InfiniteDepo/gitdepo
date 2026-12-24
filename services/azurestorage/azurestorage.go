// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package azurestorage is the Azure Files provider of repository shares ([repository] STORAGE_PROVIDER = azure): it
// creates a storage account per organization (or uses the operator's pool), its private endpoint and DNS record, and
// one NFS share per repository share. It never deletes anything. See docs/storage-layout.md.
package azurestorage

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	system_model "forgejo.org/models/system"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/process"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

func init() {
	repostorage.RegisterProvider("azure", provider{})
}

var (
	// newCredential is the workload identity of the pods (azidentity reads AZURE_CLIENT_ID, AZURE_TENANT_ID and
	// AZURE_FEDERATED_TOKEN_FILE); no key is ever stored. Tests replace it and clientOptions.
	newCredential = func() (azcore.TokenCredential, error) { return azidentity.NewDefaultAzureCredential(nil) }
	clientOptions arm.ClientOptions

	clientMu sync.Mutex
	client   *armClient
)

func getClient() (*armClient, error) {
	clientMu.Lock()
	defer clientMu.Unlock()
	if client != nil {
		return client, nil
	}
	cred, err := newCredential()
	if err != nil {
		return nil, fmt.Errorf("azure credential: %w", err)
	}
	c, err := newARMClient(setting.RepoStorage.Azure, cred, clientOptions)
	if err != nil {
		return nil, err
	}
	client = c
	return c, nil
}

var (
	accountNamePattern = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
	// shareNamePattern is Azure's rule for share names, for the shares gitdepo names (p-, o-...-direct, u-)
	shareNamePattern = regexp.MustCompile(`^(p-[1-9][0-9]*|o-[1-9][0-9]*-direct|u-[1-9][0-9]*)$`)
)

// provisionTimeout bounds one preparation of a share; a new account usually takes 1 to 3 minutes. The next run (the
// cron task or the next repository creation) goes on from what is done.
const provisionTimeout = 30 * time.Minute

// target is what a share belongs to.
type target struct {
	ownerID, groupID int64
	personal         bool
	ownerName        string
}

// resolveShare finds the owner of a share from its name: p-<project>, o-<org>-direct or u-<user>.
func resolveShare(ctx context.Context, share string) (*target, error) {
	if len(share) > 63 || !shareNamePattern.MatchString(share) {
		return nil, fmt.Errorf("invalid Azure share name %q", share)
	}
	var t target
	switch share[0] {
	case 'p':
		id, _ := strconv.ParseInt(share[2:], 10, 64)
		group, has, err := db.GetByID[repo_model.RepoGroup](ctx, id)
		if err != nil {
			return nil, err
		} else if !has {
			return nil, fmt.Errorf("share %s: project %d does not exist", share, id)
		}
		t.ownerID, t.groupID = group.OwnerID, id
	case 'o':
		t.ownerID, _ = strconv.ParseInt(share[2:len(share)-len("-direct")], 10, 64)
	default:
		t.ownerID, _ = strconv.ParseInt(share[2:], 10, 64)
		t.personal = true
	}
	owner, err := user_model.GetUserByIDIncludingTrashed(ctx, t.ownerID)
	if err != nil {
		return nil, fmt.Errorf("share %s: %w", share, err)
	}
	t.ownerName = owner.Name
	return &t, nil
}

// accountName is the account gitdepo creates for an organization (gd<install><org id>) or for personal repositories
// (gd<install>users). The install ID starts and ends with a letter, so the names of two installations never collide.
func accountName(t *target) (string, error) {
	name := "gd" + setting.RepoStorage.Azure.InstallID + "users"
	if !t.personal {
		name = "gd" + setting.RepoStorage.Azure.InstallID + strconv.FormatInt(t.ownerID, 10)
	}
	if !accountNamePattern.MatchString(name) {
		return "", fmt.Errorf("storage account name %q is not 3 to 24 lowercase letters and digits", name)
	}
	return name, nil
}

// managed reports whether gitdepo creates the account (not one of the operator's pool accounts).
func managed(account string) bool {
	return !slices.Contains(setting.RepoStorage.Azure.PoolAccounts, account)
}

// provider is the repostorage.Provider of Azure Files. A share is mounted at <shares root>/<share>.
type provider struct{}

// CreateShare answers whether the share is ready. It never waits for Azure (a new account takes minutes, and it runs
// inside the transaction that creates a repository): it starts the preparation in the background and returns
// repostorage.ErrShareNotReady, so the creation is refused with a retryable answer until the share is ready.
func (provider) CreateShare(ctx context.Context, share string) error {
	row, err := repo_model.GetAzureStorageShare(ctx, share)
	if err != nil {
		return err
	}
	if row != nil && row.Ready {
		return nil
	}
	go func() {
		pctx, _, finished := process.GetManager().AddTypedContext(graceful.GetManager().ShutdownContext(), "Azure storage for share "+share, process.SystemProcessType, true)
		defer finished()
		if err := Provision(pctx, share); err != nil {
			log.Error("Azure storage for share %s: %v", share, err)
		}
	}()
	return repostorage.ErrShareNotReady{Share: share}
}

// Usage returns the bytes the share holds, as Azure reports them.
func (provider) Usage(ctx context.Context, share string) (int64, error) {
	row, err := repo_model.GetAzureStorageShare(ctx, share)
	if err != nil || row == nil || !row.Ready {
		return 0, err // a share that doesn't exist yet holds 0 bytes
	}
	c, err := getClient()
	if err != nil {
		return 0, err
	}
	return c.shareUsage(ctx, row.Account, share)
}

// ResumeAll prepares every share whose preparation stopped (a crash, a restart, an Azure error): the cron task
// azure_storage_provision.
func ResumeAll(ctx context.Context) error {
	shares, err := repo_model.FindUnreadyAzureStorageShares(ctx)
	if err != nil {
		return err
	}
	for _, share := range shares {
		if err := Provision(ctx, share); err != nil {
			log.Error("Azure storage for share %s: %v", share, err)
		}
	}
	return nil
}

// Provision prepares a share: the account it goes to (created with its private endpoint and DNS record when gitdepo
// manages it), then the share. Each step is recorded once done, with an audit entry, so a run that stopped continues
// from there; Azure's own state decides what a step still has to do. Another instance preparing the same share makes
// it return at once.
func Provision(ctx context.Context, share string) error {
	// Azure answers 5xx while an operation runs, and a poller waits through them: bound the whole preparation
	ctx, cancel := context.WithTimeout(ctx, provisionTimeout)
	defer cancel()
	ok, held, release, err := globallock.TryLock(ctx, "azure_storage_share_"+share)
	if err != nil || !ok {
		return err
	}
	defer release()
	ctx = audit_model.WithSystem(held, "azure_storage")

	t, err := resolveShare(ctx, share)
	if err != nil {
		return err
	}
	row, err := repo_model.GetAzureStorageShare(ctx, share)
	if err != nil {
		return err
	}
	if row == nil {
		if row, err = newShareRow(ctx, share, t); err != nil {
			return err
		}
	}
	if row.Ready {
		return nil
	}
	c, err := getClient()
	if err != nil {
		return err
	}
	if managed(row.Account) {
		if err := prepareAccount(ctx, c, row.Account, t); err != nil {
			return fmt.Errorf("storage account %s: %w", row.Account, err)
		}
	}
	if err := c.ensureShare(ctx, row.Account, share); err != nil {
		return fmt.Errorf("share %s in %s: %w", share, row.Account, err)
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.MarkAzureStorageShareReady(ctx, row.ID); err != nil {
			return err
		}
		return record(ctx, "admin.azure_storage.share_created", t, share, map[string]any{
			"account": row.Account, "share": share, "quota_gib": setting.RepoStorage.Azure.ShareQuotaGiB,
		})
	})
}

// newShareRow records the account a share goes to: its organization's (or the personal one), or the pool account
// holding the fewest shares. With ACCOUNT_PER_ORG, an owner whose account doesn't exist yet goes to the pool once
// ACCOUNT_LIMIT is reached, when POOL_ACCOUNTS are set.
func newShareRow(ctx context.Context, share string, t *target) (*repo_model.AzureStorageShare, error) {
	row := &repo_model.AzureStorageShare{Share: share}
	cfg := setting.RepoStorage.Azure
	if cfg.AccountPerOrg {
		var err error
		if row.Account, err = accountName(t); err != nil {
			return nil, err
		}
		if len(cfg.PoolAccounts) == 0 {
			return row, db.Insert(ctx, row)
		}
		acc, err := repo_model.GetAzureStorageAccount(ctx, row.Account)
		if err != nil {
			return nil, err
		}
		if acc != nil {
			return row, db.Insert(ctx, row)
		}
		var reached bool
		if err := withLimitLock(ctx, func(ctx context.Context) (err error) {
			_, reached, err = accountLimitReached(ctx)
			return err
		}); err != nil {
			return nil, err
		}
		if !reached {
			return row, db.Insert(ctx, row)
		}
	}
	pool := cfg.PoolAccounts
	counts, err := repo_model.CountAzureStorageSharesByAccount(ctx, pool)
	if err != nil {
		return nil, err
	}
	row.Account = pool[0]
	for _, a := range pool[1:] {
		if counts[a] < counts[row.Account] {
			row.Account = a
		}
	}
	return row, db.Insert(ctx, row)
}

// prepareAccount creates the account, its private endpoint and its DNS record, the steps not done yet. A new account
// counts against [repository.azure] ACCOUNT_LIMIT: an administrator notice warns at 80%, and none is created at 100%.
func prepareAccount(ctx context.Context, c *armClient, name string, t *target) error {
	held, release, err := globallock.Lock(ctx, "azure_storage_account_"+name)
	if err != nil {
		return err
	}
	defer release()
	ctx = held

	acc, err := repo_model.GetAzureStorageAccount(ctx, name)
	if err != nil {
		return err
	}
	if acc == nil {
		if acc, err = newAccountRow(ctx, name, t); err != nil {
			return err
		}
	}
	if acc.Steps&repo_model.AzureAccountReady == repo_model.AzureAccountReady {
		return nil
	}
	owner := &target{ownerID: acc.OwnerID, personal: acc.OwnerID == 0, ownerName: t.ownerName} // not the share's project or user

	kind, tags := "organization", map[string]string{tagInstall: setting.RepoStorage.Azure.InstallID}
	if owner.personal {
		kind = "personal"
	} else {
		tags["gitdepo-owner-id"], tags["gitdepo-owner"] = strconv.FormatInt(owner.ownerID, 10), owner.ownerName
	}
	tags["gitdepo-kind"] = kind
	accountID, err := c.ensureAccount(ctx, name, tags)
	if err != nil {
		return err
	}
	if err := markStep(ctx, acc, repo_model.AzureAccountCreated, "admin.azure_storage.account_created", owner, map[string]any{
		"account": name, "resource_id": accountID, "location": setting.RepoStorage.Azure.Location, "sku": setting.RepoStorage.Azure.SKU,
	}); err != nil {
		return err
	}
	ips, err := c.ensureEndpoint(ctx, name, accountID)
	if err != nil {
		return fmt.Errorf("private endpoint: %w", err)
	}
	if err := markStep(ctx, acc, repo_model.AzureEndpointCreated, "admin.azure_storage.endpoint_created", owner, map[string]any{
		"account": name, "private_endpoint": endpointName(name),
	}); err != nil {
		return err
	}
	if err := c.ensureDNSRecord(ctx, name, ips); err != nil {
		return fmt.Errorf("private DNS record: %w", err)
	}
	return markStep(ctx, acc, repo_model.AzureDNSCreated, "admin.azure_storage.dns_record_created", owner, map[string]any{
		"account": name, "record": name + "." + c.zoneName,
	})
}

// markStep records a step as done, with its audit entry, unless it was recorded before.
func markStep(ctx context.Context, acc *repo_model.AzureStorageAccount, step int, action string, t *target, data map[string]any) error {
	if acc.Steps&step != 0 {
		return nil
	}
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.MarkAzureStorageAccountStep(ctx, acc.ID, step); err != nil {
			return err
		}
		return record(ctx, action, t, acc.Name, data)
	}); err != nil {
		return err
	}
	acc.Steps |= step
	return nil
}

// newAccountRow records a new account, unless ACCOUNT_LIMIT is reached; an administrator notice warns from 80%.
func newAccountRow(ctx context.Context, name string, t *target) (*repo_model.AzureStorageAccount, error) {
	var acc *repo_model.AzureStorageAccount
	err := withLimitLock(ctx, func(ctx context.Context) error {
		n, reached, err := accountLimitReached(ctx)
		if err != nil {
			return err
		} else if reached {
			return fmt.Errorf("the limit of %d storage accounts ([repository.azure] ACCOUNT_LIMIT) is reached: raise it, set POOL_ACCOUNTS or set ACCOUNT_PER_ORG = false", setting.RepoStorage.Azure.AccountLimit)
		}
		acc = &repo_model.AzureStorageAccount{Name: name, OwnerID: t.ownerID}
		if t.personal {
			acc.OwnerID = 0
		}
		if err := db.Insert(ctx, acc); err != nil {
			return err
		}
		if limit := int64(setting.RepoStorage.Azure.AccountLimit); (n+1)*5 >= limit*4 {
			msg := fmt.Sprintf("Azure storage: %d of %d storage accounts ([repository.azure] ACCOUNT_LIMIT) are in use", n+1, limit)
			log.Warn("%s", msg)
			return system_model.CreateNotice(ctx, system_model.NoticeRepository, msg)
		}
		return nil
	})
	return acc, err
}

// withLimitLock runs f under the lock of ACCOUNT_LIMIT, so counting the accounts and adding one (or posting the
// "limit reached" notice) is one step across instances.
func withLimitLock(ctx context.Context, f func(context.Context) error) error {
	held, release, err := globallock.Lock(ctx, "azure_storage_account_limit")
	if err != nil {
		return err
	}
	defer release()
	return f(held)
}

// limitNoticeKey is the app_state row holding the ACCOUNT_LIMIT for which the "limit reached" notice was posted, so
// it is posted once each time the limit is reached, not on every try.
const limitNoticeKey = "azure_storage.account_limit_notice"

// accountLimitReached counts the accounts gitdepo created and reports whether that is ACCOUNT_LIMIT. The first time
// it finds the limit reached (again: after the limit was raised, or after it found it not reached), it posts an
// administrator notice. Call it under withLimitLock.
func accountLimitReached(ctx context.Context) (int64, bool, error) {
	limit := int64(setting.RepoStorage.Azure.AccountLimit)
	n, err := repo_model.CountAzureStorageAccounts(ctx)
	if err != nil {
		return 0, false, err
	}
	noticed, err := system_model.GetAppStateContent(ctx, limitNoticeKey)
	if err != nil {
		return 0, false, err
	}
	if n < limit {
		if noticed != "" {
			err = system_model.SaveAppStateContent(ctx, limitNoticeKey, "")
		}
		return n, false, err
	}
	if noticed == strconv.FormatInt(limit, 10) {
		return n, true, nil
	}
	next := "no new storage account is created, so new organizations wait until it is raised"
	if len(setting.RepoStorage.Azure.PoolAccounts) > 0 {
		next = "new organizations' repositories go to the POOL_ACCOUNTS"
	}
	msg := fmt.Sprintf("Azure storage: the limit of %d storage accounts ([repository.azure] ACCOUNT_LIMIT) is reached: %s", limit, next)
	log.Error("%s", msg)
	return n, true, db.WithTx(ctx, func(ctx context.Context) error {
		if err := system_model.CreateNotice(ctx, system_model.NoticeRepository, msg); err != nil {
			return err
		}
		return system_model.SaveAppStateContent(ctx, limitNoticeKey, strconv.FormatInt(limit, 10))
	})
}

func record(ctx context.Context, action string, t *target, name string, data map[string]any) error {
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, Result: audit_model.ResultSuccess, OwnerID: t.ownerID, GroupID: t.groupID,
		TargetType: "azure_storage", TargetName: name, Data: data,
	})
}
