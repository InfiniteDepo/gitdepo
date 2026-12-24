// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package azurestorage

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	system_model "forgejo.org/models/system"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/log"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"

	_ "forgejo.org/models"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m)
}

const (
	orgShare  = "o-3-direct"    // org3
	orgAcct   = "gdtest3rrrrrr" // randomSuffix is mocked to r's
	userShare = "u-2"           // user2
	userAcct  = "gdtestusersrrrrrr"
)

var (
	pathAccount  = regexp.MustCompile(`/storageAccounts/[^/]+$`)
	pathEndpoint = regexp.MustCompile(`/privateEndpoints/[^/]+$`)
	pathRecord   = regexp.MustCompile(`/A/[^/]+$`)
	pathShare    = regexp.MustCompile(`/shares/[^/]+$`)
	pathStoreOp  = regexp.MustCompile(`/asyncoperations/`)
	pathNetOp    = regexp.MustCompile(`/Microsoft\.Network/locations/[^/]+/operations/`)
)

// setup points the provider at a new fake ARM, with a clean database.
func setup(t *testing.T, mutate ...func(*setting.RepoStorageAzureConfig)) *fakeARM {
	require.NoError(t, unittest.PrepareTestDatabase())
	require.NoError(t, system_model.SaveAppStateContent(db.DefaultContext, limitNoticeKey, "")) // no fixture clears it
	audit_model.ResetActivity()
	f := newFakeARM(t)
	cfg := setting.RepoStorageAzureConfig{
		SubscriptionID: fakeSub, ResourceGroup: fakeGroup, Location: "eastus2", InstallID: "test",
		AccountPerOrg: true, AccountLimit: 250, SKU: "Premium_ZRS", ShareQuotaGiB: 100,
		PrivateEndpointSubnetID: "/subscriptions/" + fakeSub + "/resourceGroups/" + fakeNetGroup + "/providers/Microsoft.Network/virtualNetworks/vnet/subnets/endpoints",
		PrivateDNSZoneID:        "/subscriptions/" + fakeSub + "/resourceGroups/" + fakeNetGroup + "/providers/Microsoft.Network/privateDnsZones/" + fakeZone,
		ResourceManagerEndpoint: f.srv.URL,
		PollInterval:            time.Millisecond,
	}
	for _, m := range mutate {
		m(&cfg)
	}
	t.Cleanup(test.MockVariableValue(&setting.RepoStorage.Azure, cfg))
	t.Cleanup(test.MockVariableValue(&newCredential, func() (azcore.TokenCredential, error) { return fakeCredential{}, nil }))
	t.Cleanup(test.MockVariableValue(&clientOptions, arm.ClientOptions{ClientOptions: policy.ClientOptions{
		Transport: f.srv.Client(),
		Retry:     policy.RetryOptions{MaxRetries: 4, RetryDelay: time.Millisecond, MaxRetryDelay: 2 * time.Second},
	}}))
	t.Cleanup(test.MockVariableValue(&client, nil))
	t.Cleanup(test.MockVariableValue(&randomSuffix, func(n int) string { return strings.Repeat("r", n) }))
	return f
}

// due makes every share's next try due now, as the cron task would see it after the backoff.
func due(t *testing.T) {
	_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE azure_storage_share SET next_attempt = 0")
	require.NoError(t, err)
}

func shareRow(t *testing.T, share string) *repo_model.AzureStorageShare {
	row, err := repo_model.GetAzureStorageShare(db.DefaultContext, share)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row
}

func auditCount(t *testing.T, action string) int {
	return unittest.GetCount(t, &audit_model.Entry{Action: action})
}

func assertReady(t *testing.T, share, account string) {
	row, err := repo_model.GetAzureStorageShare(db.DefaultContext, share)
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.True(t, row.Ready)
	assert.Equal(t, account, row.Account)
}

func TestProvisionHappyPath(t *testing.T) {
	f := setup(t)
	ctx := t.Context()

	require.NoError(t, Provision(ctx, orgShare, time.Minute))
	assertReady(t, orgShare, orgAcct)

	acc := f.accounts[orgAcct]
	assert.Equal(t, "FileStorage", acc["kind"])
	props := acc["properties"].(map[string]any)
	assert.Equal(t, "Disabled", props["publicNetworkAccess"])
	assert.Equal(t, false, props["allowSharedKeyAccess"])
	assert.Equal(t, "TLS1_2", props["minimumTlsVersion"])
	assert.Equal(t, map[string]any{
		"gitdepo-install": "test", "gitdepo-kind": "organization", "gitdepo-owner-id": "3",
	}, acc["tags"])
	assert.Equal(t, "Succeeded", f.endpoints["pe-"+orgAcct]["properties"].(map[string]any)["provisioningState"])
	assert.Equal(t, []any{map[string]any{"ipv4Address": fakeEndpointIP}},
		f.records[fakeNetGroup+"/"+fakeZone+"/"+orgAcct]["properties"].(map[string]any)["aRecords"])
	assert.EqualValues(t, 100, f.shares[orgAcct+"/"+orgShare]["properties"].(map[string]any)["shareQuota"])
	assert.EqualValues(t, 100, shareRow(t, orgShare).QuotaGiB, "the provisioned size is stored, for the unused shares list")

	// 202 polling: the account's monitor URL and the endpoint's operation were polled until done
	assert.Equal(t, 3, f.count(http.MethodGet, pathStoreOp.String()))
	assert.Equal(t, 3, f.count(http.MethodGet, pathNetOp.String()))
	for _, action := range []string{
		"admin.azure_storage.account_created", "admin.azure_storage.endpoint_created",
		"admin.azure_storage.dns_record_created", "admin.azure_storage.share_created",
	} {
		assert.Equal(t, 1, auditCount(t, action), action)
	}
	e := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.azure_storage.share_created"})
	assert.EqualValues(t, 3, e.OwnerID)
	assert.Equal(t, audit_model.ActorSystem, e.ActorType)

	// a second share of the same organization reuses the account
	group := &repo_model.RepoGroup{OwnerID: 3, Name: "proj", LowerName: "proj"}
	require.NoError(t, db.Insert(ctx, group))
	projShare := "p-" + strconv.FormatInt(group.ID, 10)
	require.NoError(t, Provision(ctx, projShare, time.Minute))
	assertReady(t, projShare, orgAcct)
	assert.Equal(t, 1, f.count(http.MethodPut, pathAccount.String()))
	assert.Equal(t, 1, f.count(http.MethodPut, pathEndpoint.String()))
	e = unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.azure_storage.share_created", GroupID: group.ID})
	assert.EqualValues(t, 3, e.OwnerID)

	// usage comes from Azure
	f.usage = 12345
	n, err := provider{}.Usage(ctx, orgShare)
	require.NoError(t, err)
	assert.EqualValues(t, 12345, n)

	// a ready share makes no request at all
	before := f.requestCount()
	require.NoError(t, Provision(ctx, orgShare, time.Minute))
	require.NoError(t, provider{}.CreateShare(ctx, orgShare))
	assert.Equal(t, before, f.requestCount())
}

func TestProvisionPersonal(t *testing.T) {
	f := setup(t)
	require.NoError(t, Provision(t.Context(), userShare, time.Minute))
	assertReady(t, userShare, userAcct)
	assert.Equal(t, map[string]any{"gitdepo-install": "test", "gitdepo-kind": "personal"}, f.accounts[userAcct]["tags"])
	acc, err := repo_model.GetAzureStorageAccount(db.DefaultContext, userAcct)
	require.NoError(t, err)
	assert.EqualValues(t, 0, acc.OwnerID)
	assert.Equal(t, repo_model.AzureAccountReady, acc.Steps)
}

func TestProvisionPool(t *testing.T) {
	f := setup(t, func(c *setting.RepoStorageAzureConfig) {
		c.AccountPerOrg, c.PoolAccounts = false, []string{"gdpoola", "gdpoolb"}
	})
	for _, name := range []string{"gdpoola", "gdpoolb"} {
		f.putAccount(name, "Succeeded", map[string]any{})
	}
	require.NoError(t, Provision(t.Context(), orgShare, time.Minute))
	require.NoError(t, Provision(t.Context(), userShare, time.Minute))
	assertReady(t, orgShare, "gdpoola")
	assertReady(t, userShare, "gdpoolb") // the account holding the fewest shares
	// the operator's accounts are neither created nor changed, and get no endpoint from gitdepo
	assert.Zero(t, f.count(http.MethodPut, pathAccount.String()))
	assert.Zero(t, f.count(http.MethodPut, pathEndpoint.String()))
	assert.Zero(t, f.count(http.MethodPut, pathRecord.String()))
	assert.Equal(t, 2, f.count(http.MethodPut, pathShare.String()))
	// pool accounts may be shared by installations: share names carry the install ID
	assert.Contains(t, f.shares, "gdpoola/test-"+orgShare)
	assert.Contains(t, f.shares, "gdpoolb/test-"+userShare)
	assert.Zero(t, auditCount(t, "admin.azure_storage.account_created"))
	assert.Equal(t, 2, auditCount(t, "admin.azure_storage.share_created"))
}

func TestProvisionThrottling(t *testing.T) {
	f := setup(t)
	// 429 with Retry-After in seconds, as ARM throttles
	f.addFault(&fault{
		method: http.MethodGet, path: pathAccount, times: 2, status: http.StatusTooManyRequests,
		code: "TooManyRequests", header: map[string]string{"Retry-After": "1"},
	})
	// 5xx with retry-after-ms on the endpoint and the share
	f.addFault(&fault{
		method: http.MethodPut, path: pathEndpoint, times: 1, status: http.StatusServiceUnavailable,
		code: "ServerBusy", header: map[string]string{"retry-after-ms": "10"},
	})
	f.addFault(&fault{
		method: http.MethodPut, path: pathShare, times: 2, status: http.StatusInternalServerError,
		code: "InternalError", header: map[string]string{"Retry-After": "1"},
	})
	f.addFault(&fault{method: http.MethodGet, path: pathNetOp, times: 1, status: http.StatusBadGateway})

	start := time.Now()
	require.NoError(t, Provision(t.Context(), orgShare, time.Minute))
	assertReady(t, orgShare, orgAcct)
	assert.GreaterOrEqual(t, time.Since(start), 4*time.Second, "Retry-After is followed")
	assert.Equal(t, 3, f.count(http.MethodGet, pathAccount.String()))
	assert.Equal(t, 2, f.count(http.MethodPut, pathEndpoint.String()))
	assert.Equal(t, 3, f.count(http.MethodPut, pathShare.String()))
	assert.Equal(t, 1, f.createdCount("account/"+orgAcct))
	assert.Equal(t, 1, f.createdCount("share/"+orgAcct+"/"+orgShare))
}

func TestProvisionConflicts(t *testing.T) {
	t.Run("account created meanwhile", func(t *testing.T) {
		f := setup(t)
		f.addFault(&fault{
			method: http.MethodPut, path: pathAccount, times: 1, status: http.StatusConflict, code: "StorageAccountAlreadyExists",
			before: func(f *fakeARM) {
				f.putAccount(orgAcct, "Succeeded", map[string]any{tagInstall: "test"})
			},
		})
		require.NoError(t, Provision(t.Context(), orgShare, time.Minute))
		assertReady(t, orgShare, orgAcct)
		assert.Equal(t, 1, auditCount(t, "admin.azure_storage.account_created"))
	})
	t.Run("account exists already", func(t *testing.T) {
		f := setup(t)
		f.putAccount(orgAcct, "Succeeded", map[string]any{tagInstall: "test"})
		require.NoError(t, Provision(t.Context(), orgShare, time.Minute))
		assertReady(t, orgShare, orgAcct)
		assert.Zero(t, f.count(http.MethodPut, pathAccount.String()))
	})
	t.Run("name taken", func(t *testing.T) {
		f := setup(t)
		f.addFault(&fault{method: http.MethodPut, path: pathAccount, times: 1, status: http.StatusConflict, code: "StorageAccountAlreadyTaken"})
		err := Provision(t.Context(), orgShare, time.Minute)
		require.ErrorContains(t, err, "StorageAccountAlreadyTaken")
		assert.Zero(t, auditCount(t, "admin.azure_storage.account_created"))
		assert.Zero(t, f.count(http.MethodPut, pathShare.String()))
	})
	t.Run("account of someone else", func(t *testing.T) {
		f := setup(t)
		f.putAccount(orgAcct, "Succeeded", map[string]any{tagInstall: "other"})
		require.ErrorContains(t, Provision(t.Context(), orgShare, time.Minute), "not created by this installation")
		assert.Zero(t, f.count(http.MethodPut, pathAccount.String()))
	})
	t.Run("account with other settings", func(t *testing.T) {
		f := setup(t)
		f.putAccount(orgAcct, "Succeeded", map[string]any{tagInstall: "test"})
		f.accounts[orgAcct]["properties"].(map[string]any)["allowSharedKeyAccess"] = true
		require.ErrorContains(t, Provision(t.Context(), orgShare, time.Minute), "other settings")
	})
	t.Run("share created meanwhile", func(t *testing.T) {
		f := setup(t)
		f.addFault(&fault{
			method: http.MethodPut, path: pathShare, times: 1, status: http.StatusConflict, code: "ShareAlreadyExists",
			before: func(f *fakeARM) {
				f.shares[orgAcct+"/"+orgShare] = f.shareBody(orgAcct, orgShare, 100, map[string]any{metaInstall: "test"})
			},
		})
		require.NoError(t, Provision(t.Context(), orgShare, time.Minute))
		assertReady(t, orgShare, orgAcct)
		assert.Equal(t, 1, auditCount(t, "admin.azure_storage.share_created"))
	})
	t.Run("endpoint created meanwhile", func(t *testing.T) {
		f := setup(t)
		f.addFault(&fault{
			method: http.MethodPut, path: pathEndpoint, times: 1, status: http.StatusConflict, code: "AnotherOperationInProgress",
			before: func(f *fakeARM) {
				f.endpoints["pe-"+orgAcct] = endpointBody("pe-"+orgAcct, accountID(orgAcct), "Succeeded", "Approved", map[string]any{tagInstall: "test"})
				endpointReady(f.endpoints["pe-"+orgAcct], orgAcct)
			},
		})
		require.NoError(t, Provision(t.Context(), orgShare, time.Minute))
		assertReady(t, orgShare, orgAcct)
	})
}

// TestProvisionResume stops the preparation at each step, as a crash or an Azure failure would, and checks that the
// next run finishes it: every resource created once, every audit entry written once, nothing done twice.
func TestProvisionResume(t *testing.T) {
	failAudit := func(action string) func(t *testing.T, f *fakeARM) {
		return func(t *testing.T, f *fakeARM) {
			// the Azure change is done but the process dies before it is recorded
			insert := audit_model.InsertEntry
			failed := false
			t.Cleanup(test.MockVariableValue(&audit_model.InsertEntry, func(ctx context.Context, e *audit_model.Entry) error {
				if e.Action == action && !failed {
					failed = true
					return errors.New("crash")
				}
				return insert(ctx, e)
			}))
		}
	}
	for name, stop := range map[string]func(t *testing.T, f *fakeARM){
		"account creation interrupted": func(t *testing.T, f *fakeARM) {
			f.addFault(&fault{method: http.MethodGet, path: pathStoreOp, times: 1, status: http.StatusBadRequest})
		},
		"account creation failed": func(t *testing.T, f *fakeARM) {
			f.addFault(&fault{method: http.MethodPut, path: pathAccount, times: 1, failOp: true})
		},
		"account created, not recorded": failAudit("admin.azure_storage.account_created"),
		"endpoint failed after the account": func(t *testing.T, f *fakeARM) {
			f.addFault(&fault{method: http.MethodPut, path: pathEndpoint, times: 1, failOp: true})
		},
		"endpoint refused": func(t *testing.T, f *fakeARM) {
			f.addFault(&fault{method: http.MethodPut, path: pathEndpoint, times: 1, status: http.StatusBadRequest, code: "InvalidResourceReference"})
		},
		"endpoint created, not recorded": failAudit("admin.azure_storage.endpoint_created"),
		"dns record refused": func(t *testing.T, f *fakeARM) {
			f.addFault(&fault{method: http.MethodPut, path: pathRecord, times: 1, status: http.StatusBadRequest, code: "BadRequest"})
		},
		"dns record created, not recorded": failAudit("admin.azure_storage.dns_record_created"),
		"share refused": func(t *testing.T, f *fakeARM) {
			f.addFault(&fault{method: http.MethodPut, path: pathShare, times: 1, status: http.StatusBadRequest, code: "InvalidHeaderValue"})
		},
		"share created, not recorded": failAudit("admin.azure_storage.share_created"),
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			stop(t, f)
			require.Error(t, Provision(t.Context(), orgShare, time.Minute))
			row, err := repo_model.GetAzureStorageShare(db.DefaultContext, orgShare)
			require.NoError(t, err)
			require.NotNil(t, row)
			assert.False(t, row.Ready)
			assert.Equal(t, 1, row.Attempts)
			assert.NotEmpty(t, row.LastError)

			require.NoError(t, ResumeAll(t.Context()))
			assert.False(t, shareRow(t, orgShare).Ready, "not before its next try")
			due(t)
			require.NoError(t, ResumeAll(t.Context()))
			assertReady(t, orgShare, orgAcct)
			for _, kind := range []string{"account/" + orgAcct, "endpoint/pe-" + orgAcct, "record/" + orgAcct, "share/" + orgAcct + "/" + orgShare} {
				assert.Equal(t, 1, f.createdCount(kind), kind)
			}
			for _, action := range []string{
				"admin.azure_storage.account_created", "admin.azure_storage.endpoint_created",
				"admin.azure_storage.dns_record_created", "admin.azure_storage.share_created",
			} {
				assert.Equal(t, 1, auditCount(t, action), action)
			}
			// a step recorded as done is never sent again
			acc, err := repo_model.GetAzureStorageAccount(db.DefaultContext, orgAcct)
			require.NoError(t, err)
			assert.Equal(t, repo_model.AzureAccountReady, acc.Steps)
			assert.LessOrEqual(t, f.count(http.MethodPut, pathAccount.String()), 2)
			assert.LessOrEqual(t, f.count(http.MethodPut, pathEndpoint.String()), 2)
		})
	}
}

func TestAccountLimit(t *testing.T) {
	ctx := t.Context()
	fill := func(t *testing.T, n int) {
		for i := range n {
			require.NoError(t, db.Insert(ctx, &repo_model.AzureStorageAccount{Name: "gdtestfill" + strconv.Itoa(i), OwnerID: int64(1000 + i)}))
		}
	}
	notices := func(*testing.T) int64 { return system_model.CountNotices(ctx) }

	t.Run("below 80%", func(t *testing.T) {
		setup(t, func(c *setting.RepoStorageAzureConfig) { c.AccountLimit = 10 })
		fill(t, 6)
		before := notices(t)
		require.NoError(t, Provision(ctx, orgShare, time.Minute)) // the 7th of 10
		assert.Equal(t, before, notices(t))
	})
	t.Run("at 80%", func(t *testing.T) {
		setup(t, func(c *setting.RepoStorageAzureConfig) { c.AccountLimit = 10 })
		fill(t, 7)
		before := notices(t)
		require.NoError(t, Provision(ctx, orgShare, time.Minute)) // the 8th of 10
		assert.Equal(t, before+1, notices(t))
		unittest.AssertExistsAndLoadBean(t, &system_model.Notice{Description: "Azure storage: 8 of 10 storage accounts ([repository.azure] ACCOUNT_LIMIT) are in use"})
	})
	t.Run("at the limit", func(t *testing.T) {
		f := setup(t, func(c *setting.RepoStorageAzureConfig) { c.AccountLimit = 10 })
		fill(t, 10)
		before := notices(t)
		require.ErrorContains(t, Provision(ctx, orgShare, time.Minute), "ACCOUNT_LIMIT")
		assert.Zero(t, f.count(http.MethodPut, pathAccount.String()))
		const reached = "Azure storage: the limit of 10 storage accounts ([repository.azure] ACCOUNT_LIMIT) is reached: no new storage account is created, so new organizations wait until it is raised"
		unittest.AssertExistsAndLoadBean(t, &system_model.Notice{Description: reached})
		// once per crossing, not on every try (the cron task retries every minute)
		require.ErrorContains(t, Provision(ctx, orgShare, time.Minute), "ACCOUNT_LIMIT")
		require.NoError(t, ResumeAll(ctx))
		assert.Equal(t, before+1, notices(t))
		// an existing account still gets its new shares
		require.NoError(t, db.Insert(ctx, &repo_model.AzureStorageAccount{Name: userAcct}))
		require.NoError(t, Provision(ctx, userShare, time.Minute))
		assertReady(t, userShare, userAcct)

		// a raised limit lets the organization's account be created; reaching the new limit is a new crossing
		setting.RepoStorage.Azure.AccountLimit = 13
		require.NoError(t, Provision(ctx, orgShare, time.Minute))
		assertReady(t, orgShare, orgAcct)
		before = notices(t)
		require.NoError(t, db.Insert(ctx, &repo_model.AzureStorageAccount{Name: "gdtestfillx", OwnerID: 999}))
		require.ErrorContains(t, Provision(ctx, "o-17-direct", time.Minute), "ACCOUNT_LIMIT") // org17's account would be the 14th
		require.NoError(t, ResumeAll(ctx))
		assert.Equal(t, before+1, notices(t))
		unittest.AssertExistsAndLoadBean(t, &system_model.Notice{Description: strings.Replace(reached, " 10 ", " 13 ", 1)})
	})
	t.Run("at the limit with a pool", func(t *testing.T) {
		f := setup(t, func(c *setting.RepoStorageAzureConfig) {
			c.AccountLimit, c.PoolAccounts = 10, []string{"gdpoola", "gdpoolb"}
		})
		f.putAccount("gdpoola", "Succeeded", map[string]any{})
		f.putAccount("gdpoolb", "Succeeded", map[string]any{})
		fill(t, 9)
		before := notices(t)
		require.NoError(t, Provision(ctx, orgShare, time.Minute)) // the 10th of 10: still the organization's own account
		assertReady(t, orgShare, orgAcct)
		require.NoError(t, Provision(ctx, userShare, time.Minute)) // limit reached: the personal account would be new, so the pool
		assertReady(t, userShare, "gdpoola")
		unittest.AssertExistsAndLoadBean(t, &system_model.Notice{
			Description: "Azure storage: the limit of 10 storage accounts ([repository.azure] ACCOUNT_LIMIT) is reached: new organizations' repositories go to the POOL_ACCOUNTS",
		})
		// a new project of an organization that has its account stays there
		group := &repo_model.RepoGroup{OwnerID: 3, Name: "proj", LowerName: "proj"}
		require.NoError(t, db.Insert(ctx, group))
		projShare := "p-" + strconv.FormatInt(group.ID, 10)
		require.NoError(t, Provision(ctx, projShare, time.Minute))
		assertReady(t, projShare, orgAcct)
		require.NoError(t, Provision(ctx, "o-17-direct", time.Minute))
		assertReady(t, "o-17-direct", "gdpoolb")
		assert.Equal(t, before+2, notices(t)) // 80% warning for the 10th account, then the limit once
		assert.Equal(t, 1, f.count(http.MethodPut, pathAccount.String()))
	})
}

func TestInvalidNames(t *testing.T) {
	f := setup(t)
	for _, share := range []string{"", "x", "p-0", "p-01", "o-3", "o-3-direct-x", "P-1", "u-2/../p-1", "p--1", "legacy", "p-1-o", "p-1-o0", "p-1-o03", "p-1-o3x", "p-1-3", "p-1-o3-o4", "o-3-o4"} {
		require.Error(t, Provision(t.Context(), share, time.Minute), share)
	}
	assert.Zero(t, f.requestCount())

	defer test.MockVariableValue(&setting.RepoStorage.Azure.InstallID, "abcdefghij")()
	_, err := newAccountName(&target{ownerID: 1234567890})
	require.ErrorContains(t, err, "no room")
	name, err := newAccountName(&target{ownerID: 12345678})
	require.NoError(t, err)
	assert.Equal(t, "gdabcdefghij12345678rrrr", name)
	name, err = newAccountName(&target{personal: true})
	require.NoError(t, err)
	assert.Equal(t, "gdabcdefghijusersrrrrrr", name)
	setting.RepoStorage.Azure.InstallID = "p"
	name, err = newAccountName(&target{ownerID: 3})
	require.NoError(t, err)
	assert.Equal(t, "gdp3rrrrrr", name, "at most 6 random characters")
}

func TestCreateShare(t *testing.T) {
	f := setup(t)
	err := provider{}.CreateShare(t.Context(), orgShare)
	require.ErrorAs(t, err, &repostorage.ErrShareNotReady{})
	assert.Equal(t, repostorage.ShareNotReadyMessage, err.Error())
	assert.Eventually(t, func() bool {
		row, err := repo_model.GetAzureStorageShare(db.DefaultContext, orgShare)
		return err == nil && row != nil && row.Ready
	}, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, provider{}.CreateShare(t.Context(), orgShare))
	assert.Equal(t, 1, f.createdCount("share/"+orgAcct+"/"+orgShare))
}

func TestNoDelete(t *testing.T) {
	f := setup(t)
	c, err := getClient()
	require.NoError(t, err)
	_, err = c.shares.Delete(t.Context(), fakeGroup, orgAcct, orgShare, nil)
	require.ErrorIs(t, err, errDeleteRefused)
	_, err = c.accounts.Delete(t.Context(), fakeGroup, orgAcct, nil)
	require.ErrorIs(t, err, errDeleteRefused)
	_, err = c.endpoints.BeginDelete(t.Context(), fakeGroup, "pe-"+orgAcct, nil)
	require.ErrorIs(t, err, errDeleteRefused)
	assert.Zero(t, f.requestCount())
}

// TestSwitchToPool switches ACCOUNT_PER_ORG off while an organization's account is half-built: its shares keep that
// account, which is finished while the endpoint settings are there and refused (never a panic) without them.
func TestSwitchToPool(t *testing.T) {
	halfBuilt := func(t *testing.T) *fakeARM {
		f := setup(t)
		f.addFault(&fault{method: http.MethodPut, path: pathEndpoint, times: 1, failOp: true})
		require.Error(t, Provision(t.Context(), orgShare, time.Minute))
		setting.RepoStorage.Azure.AccountPerOrg, setting.RepoStorage.Azure.PoolAccounts = false, []string{"gdpoola"}
		f.putAccount("gdpoola", "Succeeded", map[string]any{})
		client = nil
		due(t)
		return f
	}
	t.Run("endpoint settings kept", func(t *testing.T) {
		f := halfBuilt(t)
		require.NoError(t, ResumeAll(t.Context()))
		assertReady(t, orgShare, orgAcct)
		assert.Equal(t, 1, f.createdCount("endpoint/pe-"+orgAcct))
		require.NoError(t, Provision(t.Context(), userShare, time.Minute))
		assertReady(t, userShare, "gdpoola")
	})
	t.Run("endpoint settings removed", func(t *testing.T) {
		halfBuilt(t)
		setting.RepoStorage.Azure.PrivateEndpointSubnetID, setting.RepoStorage.Azure.PrivateDNSZoneID = "", ""
		require.ErrorContains(t, Provision(t.Context(), orgShare, time.Minute), "PRIVATE_ENDPOINT_SUBNET_ID")
		row := shareRow(t, orgShare)
		assert.False(t, row.Ready)
		assert.Equal(t, 2, row.Attempts)
		assert.True(t, row.Notified, "an error trying again won't fix is noticed at once")
		require.NoError(t, Provision(t.Context(), userShare, time.Minute))
		assertReady(t, userShare, "gdpoola")
	})
}

// TestCreateShareRecovers checks that a panic while preparing a share in the background is logged, not passed on.
func TestCreateShareRecovers(t *testing.T) {
	setup(t)
	defer test.MockVariableValue(&newCredential, func() (azcore.TokenCredential, error) { panic("boom") })()
	lc, cleanup := test.NewLogChecker(log.DEFAULT, log.ERROR)
	defer cleanup()
	lc.Filter("Azure storage for share " + orgShare + ": panic: boom")
	require.ErrorAs(t, provider{}.CreateShare(t.Context(), orgShare), &repostorage.ErrShareNotReady{})
	assert.Eventually(t, func() bool { filtered, _ := lc.Check(10 * time.Millisecond); return filtered[0] }, 10*time.Second, 20*time.Millisecond)
}

func TestFailureBackoff(t *testing.T) {
	t.Run("retryable", func(t *testing.T) {
		f := setup(t)
		f.addFault(&fault{method: http.MethodPut, path: pathShare, times: 100, status: http.StatusServiceUnavailable, code: "ServerBusy"})
		before := system_model.CountNotices(db.DefaultContext)
		var next timeutil.TimeStamp
		for i := 1; i <= noticeAfter; i++ {
			require.NoError(t, ResumeAll(t.Context()))
			if i == 1 {
				require.Error(t, Provision(t.Context(), orgShare, time.Minute))
			}
			row := shareRow(t, orgShare)
			require.Equal(t, i, row.Attempts)
			assert.Contains(t, row.LastError, "ServerBusy")
			assert.Greater(t, row.NextAttempt, next, "the wait doubles")
			next = row.NextAttempt
			// nothing is tried before it is due, neither by the cron task nor by a new repository
			n := f.requestCount()
			require.NoError(t, ResumeAll(t.Context()))
			require.ErrorAs(t, provider{}.CreateShare(t.Context(), orgShare), &repostorage.ErrShareNotReady{})
			assert.Equal(t, n, f.requestCount())
			if i < noticeAfter {
				assert.Equal(t, before, system_model.CountNotices(db.DefaultContext), "no notice before %d tries", noticeAfter)
			}
			due(t)
		}
		assert.Equal(t, before+1, system_model.CountNotices(db.DefaultContext))
		require.NoError(t, ResumeAll(t.Context()))
		assert.Equal(t, before+1, system_model.CountNotices(db.DefaultContext), "one notice")

		f.faults = nil
		due(t)
		require.NoError(t, ResumeAll(t.Context()))
		row := shareRow(t, orgShare)
		assert.True(t, row.Ready)
		assert.Zero(t, row.Attempts)
		assert.Empty(t, row.LastError)
	})
	t.Run("not retryable", func(t *testing.T) {
		f := setup(t)
		f.addFault(&fault{method: http.MethodPut, path: pathAccount, times: 1, status: http.StatusForbidden, code: "RequestDisallowedByPolicy"})
		before := system_model.CountNotices(db.DefaultContext)
		require.ErrorContains(t, Provision(t.Context(), orgShare, time.Minute), "RequestDisallowedByPolicy")
		assert.Equal(t, before+1, system_model.CountNotices(db.DefaultContext))
		notice := unittest.AssertExistsAndLoadBean(t, &system_model.Notice{}, builder.Gt{"id": 0}, builder.Like{"description", "share " + orgShare})
		assert.Contains(t, notice.Description, "after 1 tries")
		assert.Contains(t, notice.Description, "RequestDisallowedByPolicy")
	})
	t.Run("owner gone", func(t *testing.T) {
		f := setup(t)
		group := &repo_model.RepoGroup{OwnerID: 3, Name: "gone", LowerName: "gone"}
		require.NoError(t, db.Insert(db.DefaultContext, group))
		share := "p-" + strconv.FormatInt(group.ID, 10)
		f.addFault(&fault{method: http.MethodPut, path: pathEndpoint, times: 1, failOp: true})
		require.Error(t, Provision(t.Context(), share, time.Minute))
		_, err := db.DeleteByID[repo_model.RepoGroup](db.DefaultContext, group.ID)
		require.NoError(t, err)
		due(t)
		before, requests := system_model.CountNotices(db.DefaultContext), f.requestCount()
		require.NoError(t, ResumeAll(t.Context()))
		row := shareRow(t, share)
		assert.True(t, row.Abandoned)
		assert.Contains(t, row.LastError, "no longer exists")
		assert.Equal(t, before, system_model.CountNotices(db.DefaultContext))
		due(t)
		require.NoError(t, ResumeAll(t.Context()))
		require.ErrorIs(t, provider{}.CreateShare(t.Context(), share), errOwnerGone, "never ready: a move to it fails")
		assert.Equal(t, requests, f.requestCount(), "an abandoned share is never tried again")
	})
}

func TestForeignResources(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(f *fakeARM)
		err     string
	}{
		"account open to all networks": {func(f *fakeARM) {
			f.putAccount(orgAcct, "Succeeded", map[string]any{tagInstall: "test"})
			f.accounts[orgAcct]["properties"].(map[string]any)["networkAcls"].(map[string]any)["defaultAction"] = "Allow"
		}, "other settings"},
		"account with blob public access": {func(f *fakeARM) {
			f.putAccount(orgAcct, "Succeeded", map[string]any{tagInstall: "test"})
			f.accounts[orgAcct]["properties"].(map[string]any)["allowBlobPublicAccess"] = true
		}, "other settings"},
		"account with another SKU": {func(f *fakeARM) {
			f.putAccount(orgAcct, "Succeeded", map[string]any{tagInstall: "test"})
			f.accounts[orgAcct]["sku"] = map[string]any{"name": "Standard_LRS"}
		}, "other settings"},
		"endpoint of someone else": {func(f *fakeARM) {
			f.endpoints["pe-"+orgAcct] = endpointBody("pe-"+orgAcct, accountID(orgAcct), "Succeeded", "Approved", map[string]any{tagInstall: "other"})
			endpointReady(f.endpoints["pe-"+orgAcct], orgAcct)
		}, "private endpoint pe-" + orgAcct + " exists but was not created by this installation"},
		"endpoint to another account": {func(f *fakeARM) {
			f.endpoints["pe-"+orgAcct] = endpointBody("pe-"+orgAcct, accountID("gdother"), "Succeeded", "Approved", map[string]any{tagInstall: "test"})
			endpointReady(f.endpoints["pe-"+orgAcct], orgAcct)
		}, "connects to something else"},
		"endpoint not approved": {func(f *fakeARM) {
			f.endpoints["pe-"+orgAcct] = endpointBody("pe-"+orgAcct, accountID(orgAcct), "Succeeded", "Pending", map[string]any{tagInstall: "test"})
			endpointReady(f.endpoints["pe-"+orgAcct], orgAcct)
		}, "not approved"},
		"share of another installation": {func(f *fakeARM) {
			f.shares[orgAcct+"/"+orgShare] = f.shareBody(orgAcct, orgShare, 100, map[string]any{metaInstall: "other"})
		}, "share " + orgShare + " exists in " + orgAcct + " but was not created by this installation"},
		"share created meanwhile by another installation": {func(f *fakeARM) {
			f.addFault(&fault{
				method: http.MethodPut, path: pathShare, times: 1, status: http.StatusConflict, code: "ShareAlreadyExists",
				before: func(f *fakeARM) { f.shares[orgAcct+"/"+orgShare] = f.shareBody(orgAcct, orgShare, 100, nil) },
			})
		}, "not created by this installation"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			c.prepare(f)
			require.ErrorContains(t, Provision(t.Context(), orgShare, time.Minute), c.err)
			assert.False(t, shareRow(t, orgShare).Ready)
			assert.Zero(t, auditCount(t, "admin.azure_storage.share_created"))
		})
	}
	t.Run("pool share of another installation", func(t *testing.T) {
		f := setup(t, func(c *setting.RepoStorageAzureConfig) {
			c.AccountPerOrg, c.PoolAccounts = false, []string{"gdpoola"}
		})
		f.putAccount("gdpoola", "Succeeded", map[string]any{})
		f.shares["gdpoola/test-"+orgShare] = f.shareBody("gdpoola", "test-"+orgShare, 100, nil)
		require.ErrorContains(t, Provision(t.Context(), orgShare, time.Minute), "not created by this installation")
		// another installation's share of the same name never collides: its name has that install ID
		f.shares["gdpoola/other-"+userShare] = f.shareBody("gdpoola", "other-"+userShare, 100, map[string]any{metaInstall: "other"})
		require.NoError(t, Provision(t.Context(), userShare, time.Minute))
		assertReady(t, userShare, "gdpoola")
	})
	t.Run("created account echoes its settings", func(t *testing.T) {
		f := setup(t)
		require.NoError(t, Provision(t.Context(), orgShare, time.Minute))
		props := f.accounts[orgAcct]["properties"].(map[string]any)
		assert.Equal(t, "Deny", props["networkAcls"].(map[string]any)["defaultAction"])
		assert.Equal(t, false, props["allowBlobPublicAccess"])
		assert.Equal(t, "Premium_ZRS", f.accounts[orgAcct]["sku"].(map[string]any)["name"])
	})
	t.Run("share below the SKU minimum", func(t *testing.T) {
		setup(t, func(c *setting.RepoStorageAzureConfig) { c.ShareQuotaGiB = 32 })
		require.ErrorContains(t, Provision(t.Context(), orgShare, time.Minute), "x-ms-share-quota")
	})
}

// TestProjectMovedShare prepares the share of a project moved to another organization (p-<project>-o<org>) in that
// organization's account, whichever organization the project belongs to right now.
func TestProjectMovedShare(t *testing.T) {
	f := setup(t)
	defer test.MockVariableValue(&setting.RepoStorage.Provider, "azure")()
	assert.True(t, repostorage.ProjectShareFollowsOwner())
	t.Run("pool only", func(t *testing.T) {
		defer test.MockVariableValue(&setting.RepoStorage.Azure.AccountPerOrg, false)()
		assert.False(t, repostorage.ProjectShareFollowsOwner(), "every share is in the pool: a move would copy for nothing")
	})

	group := &repo_model.RepoGroup{OwnerID: 3, Name: "moving", LowerName: "moving"}
	require.NoError(t, db.Insert(db.DefaultContext, group))
	id := strconv.FormatInt(group.ID, 10)
	require.NoError(t, Provision(t.Context(), "p-"+id, time.Minute))
	assertReady(t, "p-"+id, orgAcct)

	const newAcct = "gdtest17rrrrrr" // org17
	moved := "p-" + id + "-o17"
	require.NoError(t, Provision(t.Context(), moved, time.Minute))
	assertReady(t, moved, newAcct)
	assert.Equal(t, 1, f.createdCount("share/"+newAcct+"/"+moved))
	acc, err := repo_model.GetAzureStorageAccount(db.DefaultContext, newAcct)
	require.NoError(t, err)
	assert.EqualValues(t, 17, acc.OwnerID)
	entry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.azure_storage.share_created", TargetName: moved})
	assert.EqualValues(t, 17, entry.OwnerID)
	assert.Equal(t, group.ID, entry.GroupID)

	// once the project is in the new organization, its next share there stays in the same account
	_, err = db.GetEngine(db.DefaultContext).ID(group.ID).Cols("owner_id").Update(&repo_model.RepoGroup{OwnerID: 17})
	require.NoError(t, err)
	require.NoError(t, Provision(t.Context(), "p-"+id+"-o3", time.Minute)) // and back
	assertReady(t, "p-"+id+"-o3", orgAcct)

	// refused before anything is stored or asked of Azure: a user's ID, a missing organization or project
	requests := f.requestCount()
	err = Provision(t.Context(), "p-"+id+"-o2", time.Minute)
	require.ErrorContains(t, err, "not of the kind")
	assert.True(t, isPermanent(err))
	require.ErrorIs(t, Provision(t.Context(), "p-"+id+"-o999999", time.Minute), errOwnerGone)
	require.ErrorIs(t, Provision(t.Context(), "p-999999-o17", time.Minute), errOwnerGone)
	for _, share := range []string{"p-" + id + "-o2", "p-" + id + "-o999999", "p-999999-o17"} {
		assert.Zero(t, unittest.GetCount(t, &repo_model.AzureStorageShare{Share: share}), share)
	}
	assert.Equal(t, requests, f.requestCount(), "no ARM request")

	// CreateShare answers them with the error at once, not "not ready": a move there fails instead of waiting
	require.ErrorIs(t, provider{}.CreateShare(t.Context(), "p-"+id+"-o999999"), errOwnerGone)
	require.ErrorIs(t, provider{}.CreateShare(t.Context(), "p-999999-o17"), errOwnerGone)
	assert.True(t, isPermanent(provider{}.CreateShare(t.Context(), "p-"+id+"-o2")))
	time.Sleep(100 * time.Millisecond) // a background try would have asked Azure by now
	assert.Equal(t, requests, f.requestCount(), "no ARM request")
}
