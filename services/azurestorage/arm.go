// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package azurestorage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/privatedns/armprivatedns"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage"
)

// tagInstall marks the storage accounts an installation created: an account of the same name without it is never
// taken over.
const tagInstall = "gitdepo-install"

// armClient makes the Azure Resource Manager calls of the provider. Every create is a PUT that ARM treats as
// create-or-update, preceded by a GET, so running it again after a crash continues from what exists.
type armClient struct {
	cfg       setting.RepoStorageAzureConfig
	accounts  *armstorage.AccountsClient
	shares    *armstorage.FileSharesClient
	endpoints *armnetwork.PrivateEndpointsClient
	records   *armprivatedns.RecordSetsClient
	zoneGroup string // resource group of the private DNS zone
	zoneName  string
}

// errDeleteRefused is any DELETE the provider would send but the one of a share snapshot: it never deletes other
// Azure resources.
var errDeleteRefused = errors.New("azure storage: DELETE requests are only sent for share snapshots")

// noDeletePolicy refuses every DELETE before it leaves the process, but the deletion of one share snapshot: a share
// path, exactly one x-ms-snapshot header holding a snapshot time and no query but api-version. Without that header,
// or with one Go sends empty (" " is trimmed), the same request deletes the share and all its snapshots.
type noDeletePolicy struct{}

func (noDeletePolicy) Do(req *policy.Request) (*http.Response, error) {
	if r := req.Raw(); r.Method == http.MethodDelete && !isSnapshotDelete(r) {
		return nil, errDeleteRefused
	}
	return req.Next()
}

func isSnapshotDelete(r *http.Request) bool {
	// the SDK sets x-ms-snapshot without canonicalizing its name: read both spellings
	values := append(slices.Clone(r.Header["x-ms-snapshot"]), r.Header.Values("x-ms-snapshot")...) //nolint:staticcheck // see above
	if len(values) != 1 {
		return false
	}
	if _, err := time.Parse(snapshotTimeLayout, values[0]); err != nil {
		return false
	}
	query := r.URL.Query()
	if len(query) != 1 || len(query["api-version"]) != 1 {
		return false
	}
	return shareResourcePath.MatchString(r.URL.Path)
}

var shareResourcePath = regexp.MustCompile(`^/subscriptions/[^/]+/resourceGroups/[^/]+/providers/Microsoft\.Storage/storageAccounts/[^/]+/fileServices/default/shares/[^/]+$`)

func newARMClient(cfg setting.RepoStorageAzureConfig, cred azcore.TokenCredential, opts arm.ClientOptions) (*armClient, error) {
	if cfg.ResourceManagerEndpoint != "" {
		opts.Cloud = cloud.Configuration{
			ActiveDirectoryAuthorityHost: cloud.AzurePublic.ActiveDirectoryAuthorityHost,
			Services: map[cloud.ServiceName]cloud.ServiceConfiguration{
				cloud.ResourceManager: {
					Audience: cloud.AzurePublic.Services[cloud.ResourceManager].Audience,
					Endpoint: cfg.ResourceManagerEndpoint,
				},
			},
		}
	}
	// ARM answers 429 and 5xx with Retry-After, which azcore's retry policy follows
	if opts.Retry.MaxRetries == 0 {
		opts.Retry.MaxRetries = 6
	}
	if opts.Retry.MaxRetryDelay == 0 {
		opts.Retry.MaxRetryDelay = 2 * time.Minute
	}
	opts.PerCallPolicies = append(slices.Clip(opts.PerCallPolicies), noDeletePolicy{})

	c := &armClient{cfg: cfg}
	var err error
	if c.accounts, err = armstorage.NewAccountsClient(cfg.SubscriptionID, cred, &opts); err != nil {
		return nil, err
	}
	if c.shares, err = armstorage.NewFileSharesClient(cfg.SubscriptionID, cred, &opts); err != nil {
		return nil, err
	}
	if cfg.PrivateEndpointSubnetID == "" || cfg.PrivateDNSZoneID == "" {
		// only pool accounts, which have their endpoints already; an account gitdepo started to create before
		// ACCOUNT_PER_ORG was switched off is refused by prepareAccount
		return c, nil
	}
	if c.endpoints, err = armnetwork.NewPrivateEndpointsClient(cfg.SubscriptionID, cred, &opts); err != nil {
		return nil, err
	}
	zone, err := arm.ParseResourceID(cfg.PrivateDNSZoneID)
	if err != nil && !cfg.AccountPerOrg {
		log.Warn("Azure storage: PRIVATE_DNS_ZONE_ID: %v", err) // the pool accounts don't need it
		c.endpoints = nil
		return c, nil
	} else if err != nil {
		return nil, fmt.Errorf("PRIVATE_DNS_ZONE_ID: %w", err)
	}
	c.zoneGroup, c.zoneName = zone.ResourceGroupName, zone.Name
	if c.records, err = armprivatedns.NewRecordSetsClient(zone.SubscriptionID, cred, &opts); err != nil {
		return nil, err
	}
	return c, nil
}

func statusOf(err error) int {
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		return respErr.StatusCode
	}
	return 0
}

func isNotFound(err error) bool {
	return statusOf(err) == http.StatusNotFound
}

func isConflict(err error) bool {
	return statusOf(err) == http.StatusConflict
}

func (c *armClient) poll() *runtime.PollUntilDoneOptions {
	return &runtime.PollUntilDoneOptions{Frequency: c.cfg.PollInterval}
}

// errNoEndpointSettings refuses to finish an account gitdepo started to create while the settings it needs for the
// private endpoint and DNS record are not set (ACCOUNT_PER_ORG was switched off meanwhile).
var errNoEndpointSettings = permanent(errors.New("PRIVATE_ENDPOINT_SUBNET_ID and PRIVATE_DNS_ZONE_ID are needed to finish this storage account, which gitdepo started to create with ACCOUNT_PER_ORG"))

// ensureAccount creates the storage account, or finishes a creation that stopped. An account of that name gitdepo
// didn't create (no install tag), or one with other settings, is refused.
func (c *armClient) ensureAccount(ctx context.Context, name string, tags map[string]string) (string, error) {
	resp, err := c.accounts.GetProperties(ctx, c.cfg.ResourceGroup, name, nil)
	switch {
	case err == nil:
		if err := c.checkAccount(name, resp.Account); err != nil {
			return "", err
		}
		if resp.Properties != nil && resp.Properties.ProvisioningState != nil && *resp.Properties.ProvisioningState == armstorage.ProvisioningStateSucceeded {
			return *resp.ID, nil
		}
	case !isNotFound(err):
		return "", err
	}

	params := armstorage.AccountCreateParameters{
		Kind:     new(armstorage.KindFileStorage),
		SKU:      &armstorage.SKU{Name: new(armstorage.SKUName(c.cfg.SKU))},
		Location: new(c.cfg.Location),
		Tags:     map[string]*string{},
		Properties: &armstorage.AccountPropertiesCreateParameters{
			PublicNetworkAccess:   new(armstorage.PublicNetworkAccessDisabled),
			AllowSharedKeyAccess:  new(false),
			AllowBlobPublicAccess: new(false),
			MinimumTLSVersion:     new(armstorage.MinimumTLSVersionTLS12),
			// NFS shares refuse "secure transfer required"; the account is reachable through its private endpoint only
			EnableHTTPSTrafficOnly: new(false),
			NetworkRuleSet:         &armstorage.NetworkRuleSet{DefaultAction: new(armstorage.DefaultActionDeny)},
		},
	}
	for k, v := range tags {
		params.Tags[k] = new(v)
	}
	poller, err := c.accounts.BeginCreate(ctx, c.cfg.ResourceGroup, name, params, nil)
	if err == nil {
		var done armstorage.AccountsClientCreateResponse
		if done, err = poller.PollUntilDone(ctx, c.poll()); err == nil {
			if err := c.checkAccount(name, done.Account); err != nil {
				return "", err
			}
			return *done.ID, nil
		}
	}
	if !isConflict(err) {
		return "", err
	}
	// a conflict is a success when the account is there, ours and ready (another instance created it meanwhile);
	// otherwise the name is taken (StorageAccountAlreadyTaken) or an operation still runs, and a later run retries
	resp, getErr := c.accounts.GetProperties(ctx, c.cfg.ResourceGroup, name, nil)
	if getErr != nil {
		return "", errors.Join(err, getErr)
	}
	if err := c.checkAccount(name, resp.Account); err != nil {
		return "", err
	}
	if resp.Properties == nil || resp.Properties.ProvisioningState == nil || *resp.Properties.ProvisioningState != armstorage.ProvisioningStateSucceeded {
		return "", err
	}
	return *resp.ID, nil
}

// checkAccount refuses an account this installation didn't create or whose settings differ from what it creates.
func (c *armClient) checkAccount(name string, a armstorage.Account) error {
	if a.ID == nil {
		return fmt.Errorf("storage account %s: no resource ID in the answer", name)
	}
	if v := a.Tags[tagInstall]; v == nil || *v != c.cfg.InstallID {
		return permanent(fmt.Errorf("storage account %s exists but was not created by this installation (tag %s)", name, tagInstall))
	}
	p := a.Properties
	if a.Kind == nil || *a.Kind != armstorage.KindFileStorage || p == nil ||
		a.SKU == nil || a.SKU.Name == nil || setting.RepoStorageAzureMinShareGiB[string(*a.SKU.Name)] == 0 ||
		p.PublicNetworkAccess == nil || *p.PublicNetworkAccess != armstorage.PublicNetworkAccessDisabled ||
		p.AllowSharedKeyAccess == nil || *p.AllowSharedKeyAccess ||
		p.AllowBlobPublicAccess == nil || *p.AllowBlobPublicAccess ||
		p.MinimumTLSVersion == nil || *p.MinimumTLSVersion != armstorage.MinimumTLSVersionTLS12 ||
		p.NetworkRuleSet == nil || p.NetworkRuleSet.DefaultAction == nil || *p.NetworkRuleSet.DefaultAction != armstorage.DefaultActionDeny {
		return permanent(fmt.Errorf("storage account %s exists with other settings than gitdepo creates (kind, SKU, public network access, shared key access, blob public access, minimum TLS or network rules)", name))
	}
	return nil
}

// endpointName is the private endpoint of an account.
func endpointName(account string) string {
	return "pe-" + account
}

// ensureEndpoint creates the account's private endpoint for Azure Files and returns its private IP addresses.
func (c *armClient) ensureEndpoint(ctx context.Context, account, accountID string) ([]string, error) {
	name := endpointName(account)
	resp, err := c.endpoints.Get(ctx, c.cfg.ResourceGroup, name, nil)
	switch {
	case err == nil:
		if err := c.checkEndpoint(name, accountID, resp.PrivateEndpoint); err != nil {
			return nil, err
		}
		if endpointSucceeded(resp.PrivateEndpoint) {
			return endpointIPs(account, resp.PrivateEndpoint)
		}
	case !isNotFound(err):
		return nil, err
	}
	poller, err := c.endpoints.BeginCreateOrUpdate(ctx, c.cfg.ResourceGroup, name, armnetwork.PrivateEndpoint{
		Location: new(c.cfg.Location),
		Tags:     map[string]*string{tagInstall: new(c.cfg.InstallID)},
		Properties: &armnetwork.PrivateEndpointProperties{
			Subnet: &armnetwork.Subnet{ID: new(c.cfg.PrivateEndpointSubnetID)},
			PrivateLinkServiceConnections: []*armnetwork.PrivateLinkServiceConnection{{
				Name: new(name),
				Properties: &armnetwork.PrivateLinkServiceConnectionProperties{
					PrivateLinkServiceID: new(accountID),
					GroupIDs:             []*string{new("file")},
				},
			}},
		},
	}, nil)
	if err == nil {
		var done armnetwork.PrivateEndpointsClientCreateOrUpdateResponse
		if done, err = poller.PollUntilDone(ctx, c.poll()); err == nil {
			return endpointIPs(account, done.PrivateEndpoint)
		}
	}
	if !isConflict(err) {
		return nil, err
	}
	resp, getErr := c.endpoints.Get(ctx, c.cfg.ResourceGroup, name, nil)
	if getErr != nil || !endpointSucceeded(resp.PrivateEndpoint) {
		return nil, errors.Join(err, getErr)
	}
	if err := c.checkEndpoint(name, accountID, resp.PrivateEndpoint); err != nil {
		return nil, err
	}
	return endpointIPs(account, resp.PrivateEndpoint)
}

// checkEndpoint refuses a private endpoint of that name this installation didn't create.
func (c *armClient) checkEndpoint(name, accountID string, pe armnetwork.PrivateEndpoint) error {
	if v := pe.Tags[tagInstall]; v == nil || *v != c.cfg.InstallID {
		return permanent(fmt.Errorf("private endpoint %s exists but was not created by this installation (tag %s)", name, tagInstall))
	}
	if pe.Properties == nil || len(pe.Properties.PrivateLinkServiceConnections) != 1 || len(pe.Properties.ManualPrivateLinkServiceConnections) != 0 {
		return permanent(fmt.Errorf("private endpoint %s has other connections than gitdepo creates", name))
	}
	conn := pe.Properties.PrivateLinkServiceConnections[0]
	if conn == nil || conn.Properties == nil || conn.Properties.PrivateLinkServiceID == nil ||
		!strings.EqualFold(*conn.Properties.PrivateLinkServiceID, accountID) ||
		len(conn.Properties.GroupIDs) != 1 || conn.Properties.GroupIDs[0] == nil || *conn.Properties.GroupIDs[0] != "file" {
		return permanent(fmt.Errorf("private endpoint %s connects to something else than the file service of its account", name))
	}
	return nil
}

// endpointApproved reports whether the endpoint's connection to the account is approved (gitdepo's own endpoints are
// approved automatically, as the identity may approve connections to the accounts it creates).
func endpointApproved(pe armnetwork.PrivateEndpoint) bool {
	if pe.Properties == nil || len(pe.Properties.PrivateLinkServiceConnections) != 1 {
		return false
	}
	conn := pe.Properties.PrivateLinkServiceConnections[0]
	return conn != nil && conn.Properties != nil && conn.Properties.PrivateLinkServiceConnectionState != nil &&
		conn.Properties.PrivateLinkServiceConnectionState.Status != nil && *conn.Properties.PrivateLinkServiceConnectionState.Status == "Approved"
}

func endpointSucceeded(pe armnetwork.PrivateEndpoint) bool {
	return pe.Properties != nil && pe.Properties.ProvisioningState != nil && *pe.Properties.ProvisioningState == armnetwork.ProvisioningStateSucceeded
}

// endpointIPs returns the private addresses of the account's file endpoint, once its connection is approved.
func endpointIPs(account string, pe armnetwork.PrivateEndpoint) ([]string, error) {
	if !endpointApproved(pe) {
		return nil, fmt.Errorf("private endpoint %s: its connection to %s is not approved", endpointName(account), account)
	}
	var ips []string
	if pe.Properties != nil {
		for _, dns := range pe.Properties.CustomDNSConfigs {
			if dns == nil || dns.Fqdn == nil || !strings.HasPrefix(*dns.Fqdn, account+".file.") {
				continue
			}
			for _, ip := range dns.IPAddresses {
				if ip != nil {
					ips = append(ips, *ip)
				}
			}
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("private endpoint %s has no address for %s", endpointName(account), account)
	}
	return ips, nil
}

// ensureDNSRecord points <account> in the private DNS zone at the endpoint's addresses.
func (c *armClient) ensureDNSRecord(ctx context.Context, account string, ips []string) error {
	resp, err := c.records.Get(ctx, c.zoneGroup, c.zoneName, armprivatedns.RecordTypeA, account, nil)
	if err == nil && resp.Properties != nil && sameIPs(resp.Properties.ARecords, ips) {
		return nil
	}
	if err != nil && !isNotFound(err) {
		return err
	}
	records := make([]*armprivatedns.ARecord, 0, len(ips))
	for _, ip := range ips {
		records = append(records, &armprivatedns.ARecord{IPv4Address: new(ip)})
	}
	_, err = c.records.CreateOrUpdate(ctx, c.zoneGroup, c.zoneName, armprivatedns.RecordTypeA, account, armprivatedns.RecordSet{
		Properties: &armprivatedns.RecordSetProperties{TTL: new(int64(10)), ARecords: records},
	}, nil)
	return err
}

func sameIPs(records []*armprivatedns.ARecord, ips []string) bool {
	if len(records) != len(ips) {
		return false
	}
	for _, r := range records {
		if r == nil || r.IPv4Address == nil || !slices.Contains(ips, *r.IPv4Address) {
			return false
		}
	}
	return true
}

// metaInstall is the metadata of the shares an installation created: a share of that name without it is never taken
// over (a pool account can be shared by several installations).
const metaInstall = "gitdepoinstall"

// ensureShare creates the NFS share in the account; one that this installation created already is a success.
func (c *armClient) ensureShare(ctx context.Context, account, share string) (quotaGiB int32, err error) {
	resp, err := c.shares.Get(ctx, c.cfg.ResourceGroup, account, share, nil)
	if err == nil {
		return c.checkShare(account, share, resp.FileShare)
	}
	if !isNotFound(err) {
		return 0, err
	}
	created, err := c.shares.Create(ctx, c.cfg.ResourceGroup, account, share, armstorage.FileShare{
		FileShareProperties: &armstorage.FileShareProperties{
			EnabledProtocols: new(armstorage.EnabledProtocolsNFS),
			RootSquash:       new(armstorage.RootSquashTypeNoRootSquash),
			ShareQuota:       new(c.cfg.ShareQuotaGiB),
			Metadata:         map[string]*string{metaInstall: new(c.cfg.InstallID)},
		},
	}, nil)
	if err == nil {
		return shareQuota(created.FileShare, c.cfg.ShareQuotaGiB), nil
	}
	if isConflict(err) { // ShareAlreadyExists: created meanwhile, by another instance or another installation
		resp, err = c.shares.Get(ctx, c.cfg.ResourceGroup, account, share, nil)
		if err == nil {
			return c.checkShare(account, share, resp.FileShare)
		}
	}
	return 0, err
}

// shareQuota is the provisioned size of a share, def when Azure doesn't say.
func shareQuota(fs armstorage.FileShare, def int32) int32 {
	if p := fs.FileShareProperties; p != nil && p.ShareQuota != nil {
		return *p.ShareQuota
	}
	return def
}

// checkShare refuses a share this installation didn't create, and returns its provisioned size.
func (c *armClient) checkShare(account, share string, fs armstorage.FileShare) (int32, error) {
	if p := fs.FileShareProperties; p == nil || p.Metadata[metaInstall] == nil || *p.Metadata[metaInstall] != c.cfg.InstallID {
		return 0, permanent(fmt.Errorf("share %s exists in %s but was not created by this installation (metadata %s)", share, account, metaInstall))
	}
	return shareQuota(fs, c.cfg.ShareQuotaGiB), nil
}

// shareUsage returns the bytes the share holds, as Azure reports them.
func (c *armClient) shareUsage(ctx context.Context, account, share string) (int64, error) {
	resp, err := c.shares.Get(ctx, c.cfg.ResourceGroup, account, share, &armstorage.FileSharesClientGetOptions{Expand: new("stats")})
	if err != nil {
		return 0, err
	}
	if resp.FileShareProperties == nil || resp.FileShareProperties.ShareUsageBytes == nil {
		return 0, nil
	}
	return *resp.FileShareProperties.ShareUsageBytes, nil
}
