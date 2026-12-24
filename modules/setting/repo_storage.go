// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"forgejo.org/modules/log"
)

// Layouts of new repositories on disk (see docs/storage-layout.md).
const (
	// RepoStorageLegacy puts a repository at <ROOT>/<owner>/[<project>/]<name>.git; its directories follow renames.
	RepoStorageLegacy = "legacy"
	// RepoStorageByID puts a repository at <share>/<id>.git, the share per project (p-<id>), per organization for its
	// repositories outside projects (o-<id>-direct) or per user (u-<id>); renames never move it.
	RepoStorageByID = "by-id"
)

// RepoStorage is where repositories are stored: the layout only decides where a new repository goes, every
// repository keeps the location recorded for it.
var RepoStorage = struct {
	Layout   string
	Provider string // of the shares: "local" (directories under SharesRoot) or "azure" (Azure Files shares)
	// SharesRoot is where the shares are: the local provider's directories, or the mount points of Azure Files shares
	// (each mounted at <SharesRoot>/<share>). "" = <ROOT>/.shares, read through RepoSharesRoot.
	SharesRoot string
	// MoveLockTimeout is how long a change of git data waits for a repository's storage switch before it is refused.
	MoveLockTimeout time.Duration
	// MoveRetention is how long the old copy of a moved repository is kept, read-only, for a rollback.
	MoveRetention time.Duration
	// ProjectMoveConcurrency is how many repositories of projects moved to another organization are copied at once.
	ProjectMoveConcurrency int
	// ProjectMoveBandwidth roughly caps those copies in bytes per second, averaged over an hour; 0 = no cap.
	ProjectMoveBandwidth int64
	Azure                RepoStorageAzureConfig
	// MountCheck is what the server does at start when a repository mount lacks the NFS options git needs:
	// MountCheckRefuse or MountCheckWarn (CheckRepoMounts).
	MountCheck string
}{
	Layout:          RepoStorageLegacy,
	Provider:        "local",
	MoveLockTimeout: time.Minute,
	MoveRetention:   7 * 24 * time.Hour,
	MountCheck:      MountCheckRefuse,

	ProjectMoveConcurrency: 2,
}

// RepoStorageAzureConfig is [repository.azure]: where the Azure Files provider creates its storage accounts, private
// endpoints and shares (see docs/storage-layout.md).
type RepoStorageAzureConfig struct {
	SubscriptionID string
	ResourceGroup  string
	Location       string
	// InstallID goes into the names of the storage accounts gitdepo creates: gd<install id><org id>.
	InstallID string
	// AccountPerOrg creates a storage account per organization (and one for personal repositories); false puts every
	// share in PoolAccounts, accounts the operator created.
	AccountPerOrg bool
	PoolAccounts  []string
	// AccountLimit is the number of storage accounts gitdepo may create; it warns at 80% and refuses at 100%.
	AccountLimit int
	SKU          string // Premium_ZRS or Premium_LRS
	// ShareQuotaGiB is the provisioned size of a new share.
	ShareQuotaGiB int32
	// PrivateEndpointSubnetID is the subnet of the private endpoints of the accounts gitdepo creates.
	PrivateEndpointSubnetID string
	// PrivateDNSZoneID is the privatelink.file.core.windows.net zone their A records go to.
	PrivateDNSZoneID string
	// ResourceManagerEndpoint is Azure Resource Manager's URL; "" is the public cloud's.
	ResourceManagerEndpoint string
	// PollInterval is how often a long-running Azure operation is polled when Azure doesn't say (Retry-After).
	PollInterval time.Duration
	// SnapshotDir is the directory, at the root of a mounted share, where its snapshots are read (NFS: .snapshot).
	SnapshotDir string
}

var (
	azureInstallIDPattern   = regexp.MustCompile(`^[a-z]([a-z0-9]{0,8}[a-z])?$`)
	azureAccountNamePattern = regexp.MustCompile(`^[a-z0-9]{3,24}$`)
	// RepoStorageAzureMinShareGiB is the smallest share of each SKU gitdepo creates accounts with: 100 GiB for the
	// provisioned v1 premium SKUs (32 GiB is the PremiumV2 minimum).
	RepoStorageAzureMinShareGiB = map[string]int32{"Premium_ZRS": 100, "Premium_LRS": 100}
)

func loadRepoStorageFrom(rootCfg ConfigProvider) {
	sec := rootCfg.Section("repository")
	RepoStorage.Layout = sec.Key("STORAGE_LAYOUT").MustString(RepoStorageLegacy)
	if RepoStorage.Layout != RepoStorageLegacy && RepoStorage.Layout != RepoStorageByID {
		log.Fatal("Invalid [repository] STORAGE_LAYOUT %q: must be %s or %s", RepoStorage.Layout, RepoStorageLegacy, RepoStorageByID)
	}
	RepoStorage.Provider = sec.Key("STORAGE_PROVIDER").MustString("local")
	switch RepoStorage.Provider {
	case "local":
	case "azure":
		var err error
		if RepoStorage.Azure, err = loadRepoStorageAzure(rootCfg.Section("repository.azure")); err != nil {
			log.Fatal("Invalid [repository.azure]: %v", err)
		}
	default:
		log.Fatal("Invalid [repository] STORAGE_PROVIDER %q: must be local or azure", RepoStorage.Provider)
	}
	var errTimeout, errRetention error
	RepoStorage.MoveLockTimeout, errTimeout = sec.Key("STORAGE_MOVE_LOCK_TIMEOUT").MustDuration(time.Minute)
	RepoStorage.MoveRetention, errRetention = sec.Key("STORAGE_MOVE_RETENTION").MustDuration(7 * 24 * time.Hour)
	if errTimeout != nil || errRetention != nil || RepoStorage.MoveLockTimeout <= 0 || RepoStorage.MoveRetention < 0 {
		log.Fatal("Invalid [repository] STORAGE_MOVE_LOCK_TIMEOUT or STORAGE_MOVE_RETENTION: the timeout must be positive, the retention not negative")
	}
	RepoStorage.MountCheck = sec.Key("STORAGE_MOUNT_CHECK").MustString(MountCheckRefuse)
	if RepoStorage.MountCheck != MountCheckRefuse && RepoStorage.MountCheck != MountCheckWarn {
		log.Fatal("Invalid [repository] STORAGE_MOUNT_CHECK %q: must be %s or %s", RepoStorage.MountCheck, MountCheckRefuse, MountCheckWarn)
	}
	RepoStorage.ProjectMoveConcurrency = sec.Key("STORAGE_PROJECT_MOVE_CONCURRENCY").MustInt(2)
	if RepoStorage.ProjectMoveConcurrency < 1 {
		log.Fatal("Invalid [repository] STORAGE_PROJECT_MOVE_CONCURRENCY: must be at least 1")
	}
	RepoStorage.ProjectMoveBandwidth = 0
	if sec.Key("STORAGE_PROJECT_MOVE_BANDWIDTH").String() != "" {
		if RepoStorage.ProjectMoveBandwidth = mustBytes(sec, "STORAGE_PROJECT_MOVE_BANDWIDTH"); RepoStorage.ProjectMoveBandwidth < 0 {
			log.Fatal("Invalid [repository] STORAGE_PROJECT_MOVE_BANDWIDTH: must be a size in bytes per second, e.g. 50MB")
		}
	}
	RepoStorage.SharesRoot = sec.Key("STORAGE_SHARES_ROOT").String()
	if RepoStorage.SharesRoot != "" {
		if !filepath.IsAbs(RepoStorage.SharesRoot) {
			RepoStorage.SharesRoot = filepath.Join(AppWorkPath, RepoStorage.SharesRoot)
		}
		RepoStorage.SharesRoot = filepath.Clean(RepoStorage.SharesRoot)
		if err := checkSharesRoot(RepoStorage.SharesRoot, RepoRootPath); err != nil {
			log.Fatal("Invalid [repository] STORAGE_SHARES_ROOT: %v", err)
		}
	}
}

func loadRepoStorageAzure(sec ConfigSection) (RepoStorageAzureConfig, error) {
	c := RepoStorageAzureConfig{
		SubscriptionID:          sec.Key("SUBSCRIPTION_ID").String(),
		ResourceGroup:           sec.Key("RESOURCE_GROUP").String(),
		Location:                sec.Key("LOCATION").String(),
		InstallID:               sec.Key("INSTALL_ID").String(),
		AccountPerOrg:           sec.Key("ACCOUNT_PER_ORG").MustBool(true),
		PoolAccounts:            sec.Key("POOL_ACCOUNTS").Strings(","),
		AccountLimit:            sec.Key("ACCOUNT_LIMIT").MustInt(250),
		SKU:                     sec.Key("SKU").MustString("Premium_ZRS"),
		ShareQuotaGiB:           int32(sec.Key("SHARE_QUOTA_GIB").MustInt(100)),
		PrivateEndpointSubnetID: sec.Key("PRIVATE_ENDPOINT_SUBNET_ID").String(),
		PrivateDNSZoneID:        sec.Key("PRIVATE_DNS_ZONE_ID").String(),
		ResourceManagerEndpoint: sec.Key("RESOURCE_MANAGER_ENDPOINT").String(),
		SnapshotDir:             sec.Key("SNAPSHOT_DIR").MustString(".snapshot"),
	}
	var err error
	if c.PollInterval, err = sec.Key("POLL_INTERVAL").MustDuration(10 * time.Second); err != nil || c.PollInterval < time.Second {
		return c, fmt.Errorf("POLL_INTERVAL must be a duration of at least 1s")
	}
	if c.SnapshotDir == "" || filepath.IsAbs(c.SnapshotDir) || filepath.Clean(c.SnapshotDir) != c.SnapshotDir || strings.HasPrefix(c.SnapshotDir, "..") {
		return c, fmt.Errorf("SNAPSHOT_DIR must be a relative path inside the share")
	}
	if c.SubscriptionID == "" || c.ResourceGroup == "" || c.Location == "" {
		return c, fmt.Errorf("SUBSCRIPTION_ID, RESOURCE_GROUP and LOCATION are required")
	}
	if !azureInstallIDPattern.MatchString(c.InstallID) {
		return c, fmt.Errorf("INSTALL_ID %q must be 1 to 10 lowercase letters and digits, starting and ending with a letter", c.InstallID)
	}
	minShare, ok := RepoStorageAzureMinShareGiB[c.SKU]
	if !ok {
		return c, fmt.Errorf("SKU %q must be Premium_ZRS or Premium_LRS", c.SKU)
	}
	if c.ShareQuotaGiB < minShare || c.ShareQuotaGiB > 102400 {
		return c, fmt.Errorf("SHARE_QUOTA_GIB must be between %d and 102400 with %s", minShare, c.SKU)
	}
	for _, name := range c.PoolAccounts {
		if !azureAccountNamePattern.MatchString(name) {
			return c, fmt.Errorf("POOL_ACCOUNTS: %q is no storage account name (3 to 24 lowercase letters and digits)", name)
		}
	}
	if c.AccountPerOrg {
		if c.AccountLimit <= 0 {
			return c, fmt.Errorf("ACCOUNT_LIMIT must be positive")
		}
		if c.PrivateEndpointSubnetID == "" || c.PrivateDNSZoneID == "" {
			return c, fmt.Errorf("PRIVATE_ENDPOINT_SUBNET_ID and PRIVATE_DNS_ZONE_ID are required with ACCOUNT_PER_ORG")
		}
		return c, nil
	}
	if len(c.PoolAccounts) == 0 {
		return c, fmt.Errorf("POOL_ACCOUNTS is required when ACCOUNT_PER_ORG is false")
	}
	return c, nil
}

// checkSharesRoot refuses a shares root that is the repository root or inside it where a user or organization
// directory can be (a first path part not starting with "."): renaming or deleting that owner would move or remove
// every share.
func checkSharesRoot(sharesRoot, repoRoot string) error {
	rel, err := filepath.Rel(filepath.Clean(repoRoot), sharesRoot)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil // outside the repository root
	}
	if rel == "." {
		return fmt.Errorf("%s is the repository root", sharesRoot)
	}
	if first, _, _ := strings.Cut(rel, string(filepath.Separator)); !strings.HasPrefix(first, ".") {
		return fmt.Errorf("%s is inside the repository root under %q, a name an owner can take; use a directory starting with \".\" or one outside %s", sharesRoot, first, repoRoot)
	}
	return nil
}

// RepoSharesRoot is the directory of the local provider's shares. The default is inside the repository root, in a
// directory no user name can take (names start with a letter or digit), so it is on the same volume and in dumps.
func RepoSharesRoot() string {
	if RepoStorage.SharesRoot != "" {
		return RepoStorage.SharesRoot
	}
	return filepath.Join(RepoRootPath, ".shares")
}
