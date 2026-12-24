// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package azurestorage is the Azure Files provider of repository shares ([repository] STORAGE_PROVIDER = azure): it
// creates a storage account per organization (or uses the operator's pool), its private endpoint and DNS record, and
// one NFS share per repository share, and takes the snapshots of project shares. It deletes nothing but its share
// snapshots. See docs/storage-layout.md.
package azurestorage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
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
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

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
	// shareNamePattern is Azure's rule for share names, for the shares gitdepo names (p-, p-...-o<org> for a project
	// moved to another organization, o-...-direct, u-)
	shareNamePattern = regexp.MustCompile(`^(p-[1-9][0-9]*(-o[1-9][0-9]*)?|o-[1-9][0-9]*-direct|u-[1-9][0-9]*)$`)
)

const (
	// provisionTimeout bounds one preparation started by a repository creation; a new account usually takes 1 to 3
	// minutes. The next run (the cron task or the next creation) goes on from what is done.
	provisionTimeout = 30 * time.Minute
	// resumeTimeout bounds one share in a pass of the cron task, so a stuck share doesn't hold up the others.
	resumeTimeout = 5 * time.Minute
	// noticeAfter failed tries of a share (or one that can't succeed by retrying) make an administrator notice.
	noticeAfter = 5
	// maxBackoff is the longest wait between two tries of a share.
	maxBackoff = time.Hour
)

// permanentError is a failure that trying again won't fix by itself (an Azure policy, a name taken, a foreign
// resource, the account limit): it is retried with the same backoff, but the administrators are told at once.
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

func permanent(err error) error { return permanentError{err} }

func isPermanent(err error) bool {
	if _, ok := errors.AsType[permanentError](err); ok {
		return true
	}
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		switch respErr.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
			return true
		}
		return respErr.ErrorCode == "StorageAccountAlreadyTaken"
	}
	return false
}

// errLimitReached is a share whose account can't be created at ACCOUNT_LIMIT; accountLimitReached tells the
// administrators once for all such shares.
var errLimitReached = errors.New("the limit of storage accounts ([repository.azure] ACCOUNT_LIMIT) is reached: raise it, set POOL_ACCOUNTS or set ACCOUNT_PER_ORG = false")

// errOwnerGone is a share whose project or owner was deleted: it is abandoned.
var errOwnerGone = errors.New("its project or owner no longer exists")

// target is what a share belongs to.
type target struct {
	ownerID, groupID int64
	personal         bool
}

// accountOwner is the owner of the account a gitdepo-managed share goes to: the organization, or 0 for personal
// repositories.
func (t *target) accountOwner() int64 {
	if t.personal {
		return 0
	}
	return t.ownerID
}

// resolveShare finds the owner of a share from its name: p-<project>, p-<project>-o<org> (a project moved to that
// organization: its account), o-<org>-direct or u-<user>.
func resolveShare(ctx context.Context, share string) (*target, error) {
	if len(share) > 63 || !shareNamePattern.MatchString(share) {
		return nil, permanent(fmt.Errorf("invalid Azure share name %q", share))
	}
	var t target
	switch share[0] {
	case 'p':
		project, org, moved := strings.Cut(share[2:], "-o")
		id, _ := strconv.ParseInt(project, 10, 64)
		group, has, err := db.GetByID[repo_model.RepoGroup](ctx, id)
		if err != nil {
			return nil, err
		} else if !has {
			return nil, fmt.Errorf("share %s: project %d: %w", share, id, errOwnerGone)
		}
		t.ownerID, t.groupID = group.OwnerID, id
		if moved {
			// the organization in the name, not the project's current one: the share is prepared for the move to it
			t.ownerID, _ = strconv.ParseInt(org, 10, 64)
		}
	case 'o':
		t.ownerID, _ = strconv.ParseInt(share[2:len(share)-len("-direct")], 10, 64)
	default:
		t.ownerID, _ = strconv.ParseInt(share[2:], 10, 64)
		t.personal = true
	}
	owner, err := user_model.GetUserByIDIncludingTrashed(ctx, t.ownerID)
	if user_model.IsErrUserNotExist(err) {
		return nil, fmt.Errorf("share %s: owner %d: %w", share, t.ownerID, errOwnerGone)
	} else if err != nil {
		return nil, err
	}
	if t.personal == owner.IsOrganization() {
		return nil, permanent(fmt.Errorf("share %s: owner %d is not of the kind its name says", share, t.ownerID))
	}
	return &t, nil
}

// randomSuffix makes the names of new accounts unpredictable, so that nobody can take them in advance (account names
// are global in Azure). Tests replace it.
var randomSuffix = func(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := util.CryptoRandomBytes(int64(n))
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// minSuffix is the shortest random part of an account name.
const minSuffix = 4

// newAccountName is the name of a new account for an organization (gd<install><org id><random>) or for personal
// repositories (gd<install>users<random>), with as much randomness as fits in 24 characters (at most 6). It is chosen
// once and stored. The install ID starts and ends with a letter, so the names of two installations never collide.
func newAccountName(t *target) (string, error) {
	name := "gd" + setting.RepoStorage.Azure.InstallID + "users"
	if !t.personal {
		name = "gd" + setting.RepoStorage.Azure.InstallID + strconv.FormatInt(t.ownerID, 10)
	}
	n := min(6, 24-len(name))
	if n < minSuffix {
		return "", permanent(fmt.Errorf("storage account name %q leaves no room for %d random characters in 24: use a shorter INSTALL_ID", name, minSuffix))
	}
	name += randomSuffix(n)
	if !accountNamePattern.MatchString(name) {
		return "", permanent(fmt.Errorf("storage account name %q is not 3 to 24 lowercase letters and digits", name))
	}
	return name, nil
}

// azureShareName is the name of a share in Azure: the share's own name in an account gitdepo created, prefixed with
// the install ID in a pool account, which several installations may share.
func azureShareName(managed bool, share string) string {
	if managed {
		return share
	}
	return setting.RepoStorage.Azure.InstallID + "-" + share
}

// provider is the repostorage.Provider of Azure Files. A share is mounted at <shares root>/<share>.
type provider struct{}

// ProjectShareFollowsOwner: with an account per organization a project's share is in its organization's account, so
// a project moved to another organization gets a share there (p-<project>-o<org>). In pool-only mode every share is
// in the pool whatever its owner, so a move would copy for nothing: the project keeps its share.
func (provider) ProjectShareFollowsOwner() bool { return setting.RepoStorage.Azure.AccountPerOrg }

// CreateShare answers whether the share is ready. It never waits for Azure (a new account takes minutes, and it runs
// inside the transaction that creates a repository): it starts the preparation in the background, unless a failed
// one waits for its next try, and returns repostorage.ErrShareNotReady, so the creation is refused with a retryable
// answer until the share is ready. A share that can never be ready (abandoned, its project or owner gone, a name of the
// wrong kind) returns that error instead.
func (provider) CreateShare(ctx context.Context, share string) error {
	row, err := repo_model.GetAzureStorageShare(ctx, share)
	if err != nil {
		return err
	}
	if row != nil && row.Ready {
		return nil
	}
	if row != nil && row.Abandoned {
		return fmt.Errorf("share %s: %w", share, errOwnerGone)
	}
	// a share that can never be prepared (its project or owner is gone, or not of its kind) is an error at once, not
	// "not ready" for ever: a move to it fails instead of waiting; this reads only the database
	if _, err := resolveShare(ctx, share); errors.Is(err, errOwnerGone) || isPermanent(err) {
		return err
	}
	if row == nil || row.NextAttempt <= timeutil.TimeStampNow() {
		go provisionInBackground(share)
	}
	return repostorage.ErrShareNotReady{Share: share}
}

// provisionInBackground runs Provision outside the request. A panic is logged, never passed on: it would end the
// process on every later repository creation in that share.
func provisionInBackground(share string) {
	pctx, _, finished := process.GetManager().AddTypedContext(graceful.GetManager().ShutdownContext(), "Azure storage for share "+share, process.SystemProcessType, true)
	defer finished()
	defer func() {
		if r := recover(); r != nil {
			log.Error("Azure storage for share %s: panic: %v\n%s", share, r, debug.Stack())
		}
	}()
	if err := Provision(pctx, share, provisionTimeout); err != nil {
		log.Error("Azure storage for share %s: %v", share, err)
	}
}

// Location returns the storage account and the Azure share name of a share once it is ready in Azure ("" before).
func Location(ctx context.Context, share string) (account, name string, err error) {
	row, err := repo_model.GetAzureStorageShare(ctx, share)
	if err != nil || row == nil || !row.Ready {
		return "", "", err
	}
	acc, err := repo_model.GetAzureStorageAccount(ctx, row.Account)
	if err != nil {
		return "", "", err
	}
	return row.Account, azureShareName(acc != nil, share), nil
}

// Usage returns the bytes the share holds, as Azure reports them.
func (provider) Usage(ctx context.Context, share string) (int64, error) {
	account, name, err := Location(ctx, share)
	if err != nil || account == "" {
		return 0, err // a share that doesn't exist yet holds 0 bytes
	}
	c, err := getClient()
	if err != nil {
		return 0, err
	}
	return c.shareUsage(ctx, account, name)
}

// ResumeAll prepares every share whose preparation stopped (a crash, a restart, an Azure error) and whose next try is
// due, each for at most resumeTimeout: the cron task azure_storage_provision.
func ResumeAll(ctx context.Context) error {
	shares, err := repo_model.FindDueAzureStorageShares(ctx, timeutil.TimeStampNow())
	if err != nil {
		return err
	}
	for _, share := range shares {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := Provision(ctx, share, resumeTimeout); err != nil {
			log.Error("Azure storage for share %s: %v", share, err)
		}
	}
	return nil
}

// Provision prepares a share, for at most timeout: the account it goes to (created with its private endpoint and DNS
// record when gitdepo manages it), then the share. Each step is recorded once done, with an audit entry, so a run
// that stopped continues from there; Azure's own state decides what a step still has to do. A failure is recorded on
// the share with the time of its next try. Another instance preparing the same share makes it return at once.
func Provision(ctx context.Context, share string, timeout time.Duration) error {
	ok, held, release, err := globallock.TryLock(ctx, "azure_storage_share_"+share)
	if err != nil || !ok {
		return err
	}
	defer release()
	ctx = audit_model.WithSystem(held, "azure_storage")

	row, err := repo_model.GetAzureStorageShare(ctx, share)
	if err != nil {
		return err
	}
	if row != nil && (row.Ready || row.Abandoned) {
		return nil
	}
	t, err := resolveShare(ctx, share)
	if err != nil {
		if row != nil && errors.Is(err, errOwnerGone) {
			return failed(ctx, row, err)
		}
		return err
	}
	if row == nil {
		row = &repo_model.AzureStorageShare{Share: share}
		if err := db.Insert(ctx, row); err != nil {
			return err
		}
	}
	// Azure answers 5xx while an operation runs, and a poller waits through them: bound the preparation
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := prepare(pctx, row, t); err != nil {
		if ctx.Err() != nil {
			return err // stopped from outside (shutdown): not a failure of the share
		}
		return failed(ctx, row, err)
	}
	return nil
}

// prepare runs the steps of a share not done yet, and records it ready.
func prepare(ctx context.Context, row *repo_model.AzureStorageShare, t *target) error {
	if row.Account == "" {
		if err := allocate(ctx, row, t); err != nil {
			return err
		}
	}
	acc, err := repo_model.GetAzureStorageAccount(ctx, row.Account)
	if err != nil {
		return err
	}
	c, err := getClient()
	if err != nil {
		return err
	}
	if acc != nil {
		if err := prepareAccount(ctx, c, acc); err != nil {
			return fmt.Errorf("storage account %s: %w", row.Account, err)
		}
	}
	name := azureShareName(acc != nil, row.Share)
	quota, err := c.ensureShare(ctx, row.Account, name)
	if err != nil {
		return fmt.Errorf("share %s in %s: %w", name, row.Account, err)
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.MarkAzureStorageShareReady(ctx, row.ID, quota); err != nil {
			return err
		}
		return record(ctx, "admin.azure_storage.share_created", t, row.Share, map[string]any{
			"account": row.Account, "share": name, "quota_gib": quota,
		})
	})
}

// failed records a failed try of the share: the error and when to try again (1 minute, doubling up to an hour), or
// abandons it when its project or owner is gone. After noticeAfter tries, or at once for an error that trying again
// won't fix, the administrators get one notice.
func failed(ctx context.Context, row *repo_model.AzureStorageShare, cause error) error {
	ctx = context.WithoutCancel(ctx)
	row.Attempts++
	row.LastError = util.StripControl(cause.Error())
	if len(row.LastError) > 1000 {
		row.LastError = row.LastError[:1000]
	}
	row.Abandoned = errors.Is(cause, errOwnerGone)
	row.NextAttempt = timeutil.TimeStampNow().Add(int64(min(maxBackoff, time.Minute<<min(row.Attempts-1, 10)) / time.Second))
	notify := !row.Notified && !row.Abandoned && !errors.Is(cause, errLimitReached) && (row.Attempts >= noticeAfter || isPermanent(cause))
	row.Notified = row.Notified || notify
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.RecordAzureStorageShareFailure(ctx, row); err != nil {
			return err
		}
		if !notify {
			return nil
		}
		msg := fmt.Sprintf("Azure storage: share %s (account %s) could not be prepared after %d tries; repositories can't be created in it until it is. Next try at %s. Error: %s",
			row.Share, cmp.Or(row.Account, "not chosen yet"), row.Attempts, row.NextAttempt.AsTime().UTC().Format(time.RFC3339), row.LastError)
		return system_model.CreateNotice(ctx, system_model.NoticeRepository, msg)
	}); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// allocate chooses the account of a share: its organization's (or the personal one), created now if it is the
// first, or the pool account holding the fewest shares. Counting and adding are one step across instances, under the
// allocation lock: ACCOUNT_LIMIT is never overshot. With ACCOUNT_PER_ORG, an owner whose account would be new goes to
// the pool once ACCOUNT_LIMIT is reached, when POOL_ACCOUNTS are set; otherwise it waits.
func allocate(ctx context.Context, row *repo_model.AzureStorageShare, t *target) error {
	held, release, err := globallock.Lock(ctx, "azure_storage_alloc")
	if err != nil {
		return err
	}
	defer release()
	ctx = held
	cfg := setting.RepoStorage.Azure

	if cfg.AccountPerOrg {
		acc, err := repo_model.GetAzureStorageAccountByOwner(ctx, t.accountOwner())
		if err != nil {
			return err
		}
		if acc == nil {
			n, reached, err := accountLimitReached(ctx)
			if err != nil {
				return err
			}
			if reached && len(cfg.PoolAccounts) == 0 {
				return errLimitReached
			}
			if !reached {
				if acc, err = newAccountRow(ctx, n, t); err != nil {
					return err
				}
			}
		}
		if acc != nil {
			row.Account = acc.Name
			return repo_model.SetAzureStorageShareAccount(ctx, row.ID, row.Account)
		}
	}
	if len(cfg.PoolAccounts) == 0 {
		return permanent(errors.New("POOL_ACCOUNTS is empty"))
	}
	counts, err := repo_model.CountAzureStorageSharesByAccount(ctx, cfg.PoolAccounts)
	if err != nil {
		return err
	}
	row.Account = cfg.PoolAccounts[0]
	for _, a := range cfg.PoolAccounts[1:] {
		if counts[a] < counts[row.Account] {
			row.Account = a
		}
	}
	return repo_model.SetAzureStorageShareAccount(ctx, row.ID, row.Account)
}

// newAccountRow records a new account, the n+1th; an administrator notice warns from 80% of ACCOUNT_LIMIT.
func newAccountRow(ctx context.Context, n int64, t *target) (*repo_model.AzureStorageAccount, error) {
	name, err := newAccountName(t)
	if err != nil {
		return nil, err
	}
	acc := &repo_model.AzureStorageAccount{Name: name, OwnerID: t.accountOwner()}
	if err := db.Insert(ctx, acc); err != nil {
		return nil, err
	}
	if limit := int64(setting.RepoStorage.Azure.AccountLimit); (n+1)*5 >= limit*4 {
		msg := fmt.Sprintf("Azure storage: %d of %d storage accounts ([repository.azure] ACCOUNT_LIMIT) are in use", n+1, limit)
		log.Warn("%s", msg)
		return acc, system_model.CreateNotice(ctx, system_model.NoticeRepository, msg)
	}
	return acc, nil
}

// prepareAccount creates the account, its private endpoint and its DNS record, the steps not done yet.
func prepareAccount(ctx context.Context, c *armClient, acc *repo_model.AzureStorageAccount) error {
	if acc.Steps&repo_model.AzureAccountReady == repo_model.AzureAccountReady {
		return nil
	}
	if c.endpoints == nil || c.records == nil {
		return errNoEndpointSettings
	}
	held, release, err := globallock.Lock(ctx, "azure_storage_account_"+acc.Name)
	if err != nil {
		return err
	}
	defer release()
	ctx = held
	if acc, err = repo_model.GetAzureStorageAccount(ctx, acc.Name); err != nil {
		return err
	}
	owner := &target{ownerID: acc.OwnerID, personal: acc.OwnerID == 0}

	kind, tags := "organization", map[string]string{tagInstall: setting.RepoStorage.Azure.InstallID}
	if owner.personal {
		kind = "personal"
	} else {
		tags["gitdepo-owner-id"] = strconv.FormatInt(owner.ownerID, 10)
	}
	tags["gitdepo-kind"] = kind
	name := acc.Name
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

// limitNoticeKey is the app_state row holding the ACCOUNT_LIMIT for which the "limit reached" notice was posted, so
// it is posted once each time the limit is reached, not on every try.
const limitNoticeKey = "azure_storage.account_limit_notice"

// accountLimitReached counts the accounts gitdepo created and reports whether that is ACCOUNT_LIMIT. The first time
// it finds the limit reached (again: after the limit was raised, or after it found it not reached), it posts an
// administrator notice. Call it under the allocation lock.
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

func record(ctx context.Context, action string, t *target, name string, data map[string]any) error {
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, Result: audit_model.ResultSuccess, OwnerID: t.ownerID, GroupID: t.groupID,
		TargetType: "azure_storage", TargetName: name, Data: data,
	})
}
