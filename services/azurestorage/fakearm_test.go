// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package azurestorage

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.org/modules/json"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

// fakeARM is an Azure Resource Manager for the resources the provider uses: storage accounts (202 + Location
// polling), file shares (synchronous), private endpoints (201 + Azure-AsyncOperation polling) and private DNS A
// records (synchronous). Bodies and error shapes follow the examples of the Azure REST API specs
// (Microsoft.Storage 2024-01-01, Microsoft.Network 2025-01-01, privatedns 2024-06-01). It records every request.
type fakeARM struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	requests  []string // "METHOD path"
	accounts  map[string]map[string]any
	endpoints map[string]map[string]any
	records   map[string]map[string]any
	shares    map[string]map[string]any // "<account>/<share>"
	snapshots map[string][]string       // "<account>/<share>" -> snapshot times, oldest first
	// onSnapshot runs when a snapshot is taken, to make its files appear as Azure would on the mount
	onSnapshot func(account, share, snapshot string)
	// unsafeDeletes counts DELETE requests that would delete more than one share snapshot
	unsafeDeletes int
	nextSnap      time.Time
	ops           map[string]*fakeOp
	created       map[string]int // resource kind and name -> times it went from absent to present
	usage         int64
	faults        []*fault
	nextOp        int
	// pollsBeforeDone is how many polls of an operation answer "in progress" first.
	pollsBeforeDone int
}

type fakeOp struct {
	remaining int
	fail      bool
	done      func() // makes the resource exist, once the operation succeeds
	finalBody func() map[string]any
}

// fault answers the next `times` requests whose method and path match with status (and an ARM error body), after
// running before (e.g. to make a resource exist, as another instance would).
type fault struct {
	method string
	path   *regexp.Regexp
	times  int
	status int
	code   string
	header map[string]string
	before func(f *fakeARM)
	// failOp makes the operation the request starts end as Failed instead of answering with status.
	failOp bool
}

const (
	fakeSub        = "00000000-0000-0000-0000-000000000001"
	fakeGroup      = "gitdepo"
	fakeNetGroup   = "network"
	fakeZone       = "privatelink.file.core.windows.net"
	fakeEndpointIP = "10.20.0.4"
)

var (
	reAccount = regexp.MustCompile(`^/subscriptions/([^/]+)/resourceGroups/([^/]+)/providers/Microsoft\.Storage/storageAccounts/([^/]+)$`)
	reShares  = regexp.MustCompile(`^/subscriptions/([^/]+)/resourceGroups/([^/]+)/providers/Microsoft\.Storage/storageAccounts/([^/]+)/fileServices/default/shares$`)
	reShare   = regexp.MustCompile(`^/subscriptions/([^/]+)/resourceGroups/([^/]+)/providers/Microsoft\.Storage/storageAccounts/([^/]+)/fileServices/default/shares/([^/]+)$`)
	reStoreOp = regexp.MustCompile(`^/subscriptions/([^/]+)/providers/Microsoft\.Storage/locations/([^/]+)/asyncoperations/([^/]+)$`)
	reNetOp   = regexp.MustCompile(`^/subscriptions/([^/]+)/providers/Microsoft\.Network/locations/([^/]+)/operations/([^/]+)$`)
	reEnd     = regexp.MustCompile(`^/subscriptions/([^/]+)/resourceGroups/([^/]+)/providers/Microsoft\.Network/privateEndpoints/([^/]+)$`)
	reRecord  = regexp.MustCompile(`^/subscriptions/([^/]+)/resourceGroups/([^/]+)/providers/Microsoft\.Network/privateDnsZones/([^/]+)/A/([^/]+)$`)
)

func newFakeARM(t *testing.T) *fakeARM {
	f := &fakeARM{
		t: t, accounts: map[string]map[string]any{}, endpoints: map[string]map[string]any{}, records: map[string]map[string]any{},
		shares: map[string]map[string]any{}, ops: map[string]*fakeOp{}, created: map[string]int{}, pollsBeforeDone: 2,
		snapshots: map[string][]string{}, nextSnap: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
	}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		f.srv.Close()
		if f.unsafeDeletes > 0 {
			t.Errorf("the provider sent %d DELETE requests that weren't of one share snapshot", f.unsafeDeletes)
		}
	})
	return f
}

// fakeCredential is a token credential for the fake ARM: no Azure identity is involved.
type fakeCredential struct{}

func (fakeCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "fake-token", ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func (f *fakeARM) addFault(ft *fault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults = append(f.faults, ft)
}

// count returns how many requests matched method and the path pattern.
func (f *fakeARM) count(method, path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	re := regexp.MustCompile(path)
	n := 0
	for _, r := range f.requests {
		m, p, _ := strings.Cut(r, " ")
		if m == method && re.MatchString(p) {
			n++
		}
	}
	return n
}

func (f *fakeARM) createdCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created[key]
}

func (f *fakeARM) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("x-ms-request-id", "00000000-0000-0000-0000-00000000abcd")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func armError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message}})
}

func (f *fakeARM) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer fake-token" {
		armError(w, http.StatusUnauthorized, "AuthenticationFailed", "Authentication failed. The 'Authorization' header is missing.")
		return
	}
	if r.URL.Query().Get("api-version") == "" {
		armError(w, http.StatusBadRequest, "MissingApiVersionParameter", "The api-version query parameter (?api-version=) is required for all requests.")
		return
	}
	var body map[string]any
	if r.Method == http.MethodPut {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			armError(w, http.StatusBadRequest, "InvalidRequestContent", "The request content was invalid and could not be deserialized.")
			return
		}
	}

	var failOp bool
	for _, ft := range f.faults {
		if ft.times == 0 || ft.method != r.Method || !ft.path.MatchString(r.URL.Path) {
			continue
		}
		ft.times--
		if ft.before != nil {
			ft.before(f)
		}
		if ft.failOp {
			failOp = true
			break
		}
		for k, v := range ft.header {
			w.Header().Set(k, v)
		}
		code := ft.code
		if code == "" {
			code = http.StatusText(ft.status)
		}
		armError(w, ft.status, code, "injected by the test")
		return
	}

	p := r.URL.Path
	if r.Method == http.MethodDelete && (r.Header.Get("x-ms-snapshot") == "" || !reShare.MatchString(p)) {
		f.unsafeDeletes++
	}
	switch {
	case reShares.MatchString(p):
		f.serveShareList(w, r, reShares.FindStringSubmatch(p)[3])
	case reShare.MatchString(p):
		m := reShare.FindStringSubmatch(p)
		f.serveShare(w, r, m[3], m[4], body)
	case reAccount.MatchString(p):
		m := reAccount.FindStringSubmatch(p)
		f.serveAccount(w, r, m[2], m[3], body, failOp)
	case reEnd.MatchString(p):
		m := reEnd.FindStringSubmatch(p)
		f.serveEndpoint(w, r, m[3], body, failOp)
	case reRecord.MatchString(p):
		m := reRecord.FindStringSubmatch(p)
		f.serveRecord(w, r, m[2], m[3], m[4], body)
	case reStoreOp.MatchString(p):
		f.serveStorageOp(w, reStoreOp.FindStringSubmatch(p)[3])
	case reNetOp.MatchString(p):
		f.serveNetworkOp(w, reNetOp.FindStringSubmatch(p)[3])
	default:
		armError(w, http.StatusNotFound, "InvalidResourceType", "The resource type could not be found in the namespace for api version.")
	}
}

func accountID(name string) string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Storage/storageAccounts/%s", fakeSub, fakeGroup, name)
}

// putAccount makes an account exist as the operator or another instance would have made it, with the settings
// gitdepo creates; a test changes them in f.accounts.
func (f *fakeARM) putAccount(name, state string, tags map[string]any) {
	f.storeAccount(name, state, map[string]any{
		"kind": "FileStorage", "sku": map[string]any{"name": "Premium_ZRS"}, "tags": tags,
		"properties": map[string]any{
			"publicNetworkAccess": "Disabled", "allowSharedKeyAccess": false, "minimumTlsVersion": "TLS1_2",
			"supportsHttpsTrafficOnly": false, "allowBlobPublicAccess": false,
			"networkAcls": map[string]any{"bypass": "AzureServices", "defaultAction": "Deny", "ipRules": []any{}, "virtualNetworkRules": []any{}},
		},
	})
}

// storeAccount stores an account as ARM answers it, from the settings of a create request: what was asked is what
// a later GET shows, so a wrong request is caught by the provider's own checks.
func (f *fakeARM) storeAccount(name, state string, req map[string]any) {
	asked, _ := req["properties"].(map[string]any)
	props := map[string]any{
		"provisioningState": state, "creationTime": "2026-12-24T10:00:00.0000000Z",
		"primaryEndpoints": map[string]any{"file": "https://" + name + ".file.core.windows.net/"},
		"primaryLocation":  "eastus2", "statusOfPrimary": "available",
	}
	for _, k := range []string{"publicNetworkAccess", "allowSharedKeyAccess", "minimumTlsVersion", "allowBlobPublicAccess"} {
		if v, ok := asked[k]; ok {
			props[k] = v
		}
	}
	if v, ok := asked["supportsHttpsTrafficOnly"]; ok {
		props["supportsHttpsTrafficOnly"] = v
	}
	if acls, ok := asked["networkAcls"].(map[string]any); ok {
		props["networkAcls"] = acls
	} else {
		props["networkAcls"] = map[string]any{"bypass": "AzureServices", "defaultAction": "Allow", "ipRules": []any{}, "virtualNetworkRules": []any{}}
	}
	sku, _ := req["sku"].(map[string]any)
	f.accounts[name] = map[string]any{
		"id": accountID(name), "name": name, "type": "Microsoft.Storage/storageAccounts", "location": "eastus2", "kind": req["kind"],
		"sku": map[string]any{"name": sku["name"], "tier": "Premium"}, "tags": req["tags"], "properties": props,
	}
}

func (f *fakeARM) serveAccount(w http.ResponseWriter, r *http.Request, group, name string, body map[string]any, failOp bool) {
	if group != fakeGroup {
		armError(w, http.StatusNotFound, "ResourceGroupNotFound", "Resource group '"+group+"' could not be found.")
		return
	}
	acc, has := f.accounts[name]
	switch r.Method {
	case http.MethodGet:
		if !has {
			armError(w, http.StatusNotFound, "ResourceNotFound", "The Resource 'Microsoft.Storage/storageAccounts/"+name+"' under resource group '"+group+"' was not found.")
			return
		}
		writeJSON(w, http.StatusOK, acc)
	case http.MethodPut:
		if has && acc["properties"].(map[string]any)["provisioningState"] == "Succeeded" {
			writeJSON(w, http.StatusOK, acc) // an update with the same settings
			return
		}
		props, _ := body["properties"].(map[string]any)
		if body["kind"] != "FileStorage" || props["publicNetworkAccess"] != "Disabled" || props["allowSharedKeyAccess"] != false || props["minimumTlsVersion"] != "TLS1_2" {
			armError(w, http.StatusBadRequest, "RequestDisallowedByPolicy", "Resource '"+name+"' was disallowed by policy.")
			return
		}
		if !has {
			f.storeAccount(name, "Creating", body)
			f.created["account/"+name]++
		}
		id := f.newOp(&fakeOp{fail: failOp, done: func() {
			f.accounts[name]["properties"].(map[string]any)["provisioningState"] = "Succeeded"
		}, finalBody: func() map[string]any { return f.accounts[name] }})
		w.Header().Set("Location", fmt.Sprintf("%s/subscriptions/%s/providers/Microsoft.Storage/locations/eastus2/asyncoperations/%s?monitor=true&api-version=2024-01-01", f.srv.URL, fakeSub, id))
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusAccepted)
	default:
		armError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "The requested method is not allowed.")
	}
}

func (f *fakeARM) newOp(op *fakeOp) string {
	f.nextOp++
	op.remaining = f.pollsBeforeDone
	id := fmt.Sprintf("op%04d", f.nextOp)
	f.ops[id] = op
	return id
}

// serveStorageOp is the monitor URL of a storage account creation (Location): 202 while it runs, then the account.
func (f *fakeARM) serveStorageOp(w http.ResponseWriter, id string) {
	op := f.ops[id]
	if op == nil {
		armError(w, http.StatusNotFound, "OperationNotFound", "The operation was not found.")
		return
	}
	if op.remaining > 0 {
		op.remaining--
		w.Header().Set("Location", f.srv.URL+"/subscriptions/"+fakeSub+"/providers/Microsoft.Storage/locations/eastus2/asyncoperations/"+id+"?monitor=true&api-version=2024-01-01")
		w.Header().Set("retry-after-ms", "1")
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if op.fail {
		// the account is left Failed, which the final answer says (5xx would only make the poller wait)
		body := op.finalBody()
		body["properties"].(map[string]any)["provisioningState"] = "Failed"
		writeJSON(w, http.StatusOK, body)
		return
	}
	op.done()
	writeJSON(w, http.StatusOK, op.finalBody())
}

// serveNetworkOp is an Azure-AsyncOperation status resource of the network provider.
func (f *fakeARM) serveNetworkOp(w http.ResponseWriter, id string) {
	op := f.ops[id]
	switch {
	case op == nil:
		armError(w, http.StatusNotFound, "OperationNotFound", "The operation was not found.")
	case op.remaining > 0:
		op.remaining--
		w.Header().Set("retry-after-ms", "1")
		writeJSON(w, http.StatusOK, map[string]any{"status": "InProgress"})
	case op.fail:
		writeJSON(w, http.StatusOK, map[string]any{"status": "Failed", "error": map[string]any{
			"code": "PrivateEndpointCreationFailed", "message": "Call to Microsoft.Storage/storageAccounts failed. Error message: injected by the test",
		}})
	default:
		op.done()
		writeJSON(w, http.StatusOK, map[string]any{"status": "Succeeded"})
	}
}

func (f *fakeARM) serveEndpoint(w http.ResponseWriter, r *http.Request, name string, body map[string]any, failOp bool) {
	pe, has := f.endpoints[name]
	switch r.Method {
	case http.MethodGet:
		if !has {
			armError(w, http.StatusNotFound, "ResourceNotFound", "The Resource 'Microsoft.Network/privateEndpoints/"+name+"' under resource group '"+fakeGroup+"' was not found.")
			return
		}
		writeJSON(w, http.StatusOK, pe)
	case http.MethodPut:
		props, _ := body["properties"].(map[string]any)
		conns, _ := props["privateLinkServiceConnections"].([]any)
		if len(conns) != 1 {
			armError(w, http.StatusBadRequest, "InvalidRequestFormat", "Cannot parse the request.")
			return
		}
		target := conns[0].(map[string]any)["properties"].(map[string]any)["privateLinkServiceId"].(string)
		account := target[strings.LastIndex(target, "/")+1:]
		if _, ok := f.accounts[account]; !ok {
			armError(w, http.StatusBadRequest, "PrivateLinkServiceNotFound", "Private link service "+target+" not found.")
			return
		}
		tags, _ := body["tags"].(map[string]any)
		resource := endpointBody(name, target, "Updating", "Approved", tags)
		resource["location"], resource["properties"].(map[string]any)["subnet"] = body["location"], props["subnet"]
		status := http.StatusOK
		if !has {
			status = http.StatusCreated
		}
		opID := f.newOp(&fakeOp{fail: failOp, done: func() {
			endpointReady(f.endpoints[name], account)
			f.created["endpoint/"+name]++
		}})
		if failOp {
			// a failed creation leaves the resource in the Failed state
			f.ops[opID].done = func() {}
			resource["properties"].(map[string]any)["provisioningState"] = "Failed"
		}
		if !has || failOp {
			f.endpoints[name] = resource
		}
		w.Header().Set("Azure-AsyncOperation", fmt.Sprintf("%s/subscriptions/%s/providers/Microsoft.Network/locations/eastus2/operations/%s?api-version=2025-01-01", f.srv.URL, fakeSub, opID))
		w.Header().Set("Retry-After", "0")
		writeJSON(w, status, resource)
	default:
		armError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "The requested method is not allowed.")
	}
}

// endpointBody is a private endpoint as ARM answers it, connected to target (an account's resource ID).
func endpointBody(name, target, state, approval string, tags map[string]any) map[string]any {
	id := fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/privateEndpoints/%s", fakeSub, fakeGroup, name)
	return map[string]any{
		"name": name, "id": id, "etag": `W/"00000000-0000-0000-0000-000000000002"`, "type": "Microsoft.Network/privateEndpoints",
		"location": "eastus2", "tags": tags,
		"properties": map[string]any{
			"provisioningState": state, "resourceGuid": "00000000-0000-0000-0000-000000000003",
			"privateLinkServiceConnections": []any{map[string]any{
				"name": name, "id": id + "/privateLinkServiceConnections/" + name,
				"properties": map[string]any{
					"provisioningState": "Succeeded", "privateLinkServiceId": target, "groupIds": []any{"file"},
					"privateLinkServiceConnectionState": map[string]any{"status": approval, "description": "Auto-Approved", "actionsRequired": "None"},
				},
			}},
			"manualPrivateLinkServiceConnections": []any{},
			"networkInterfaces":                   []any{map[string]any{"id": "/subscriptions/" + fakeSub + "/resourceGroups/" + fakeGroup + "/providers/Microsoft.Network/networkInterfaces/" + name + ".nic.0001"}},
			"customDnsConfigs":                    []any{},
		},
	}
}

// endpointReady makes an endpoint succeeded with its address, as once its creation is done.
func endpointReady(pe map[string]any, account string) {
	pe["properties"].(map[string]any)["provisioningState"] = "Succeeded"
	pe["properties"].(map[string]any)["customDnsConfigs"] = []any{map[string]any{
		"fqdn": account + ".file.core.windows.net", "ipAddresses": []any{fakeEndpointIP},
	}}
}

func (f *fakeARM) serveRecord(w http.ResponseWriter, r *http.Request, group, zone, name string, body map[string]any) {
	key := group + "/" + zone + "/" + name
	rec, has := f.records[key]
	switch r.Method {
	case http.MethodGet:
		if !has {
			armError(w, http.StatusNotFound, "NotFound", "The resource record '"+name+"' does not exist in resource group '"+group+"' of subscription '"+fakeSub+"'.")
			return
		}
		writeJSON(w, http.StatusOK, rec)
	case http.MethodPut:
		props, _ := body["properties"].(map[string]any)
		rec = map[string]any{
			"id":   fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.Network/privateDnsZones/%s/A/%s", fakeSub, group, zone, name),
			"name": name, "type": "Microsoft.Network/privateDnsZones/A", "etag": "00000000-0000-0000-0000-000000000004",
			"properties": map[string]any{"fqdn": name + "." + zone + ".", "ttl": props["ttl"], "aRecords": props["aRecords"], "isAutoRegistered": false},
		}
		f.records[key] = rec
		if !has {
			f.created["record/"+name]++
			writeJSON(w, http.StatusCreated, rec)
			return
		}
		writeJSON(w, http.StatusOK, rec)
	default:
		armError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "The requested method is not allowed.")
	}
}

func (f *fakeARM) shareBody(account, share string, quota any, metadata map[string]any) map[string]any {
	return map[string]any{
		"id":   accountID(account) + "/fileServices/default/shares/" + share,
		"name": share, "type": "Microsoft.Storage/storageAccounts/fileServices/shares", "etag": `"0x8DCD6D1F2A1B0C3"`,
		"properties": map[string]any{
			"enabledProtocols": "NFS", "rootSquash": "NoRootSquash", "shareQuota": quota, "accessTier": "Premium", "metadata": metadata,
			"lastModifiedTime": "2026-12-24T10:00:00Z", "leaseStatus": "unlocked", "leaseState": "available",
		},
	}
}

func (f *fakeARM) serveShare(w http.ResponseWriter, r *http.Request, account, share string, body map[string]any) {
	if acc, ok := f.accounts[account]; !ok || acc["properties"].(map[string]any)["provisioningState"] != "Succeeded" {
		armError(w, http.StatusNotFound, "ParentResourceNotFound", "Can not perform requested operation on nested resource. Parent resource '"+account+"' not found.")
		return
	}
	key := account + "/" + share
	sh, has := f.shares[key]
	if r.Method == http.MethodPut && r.URL.Query().Get("$expand") == "snapshots" {
		f.takeSnapshot(w, account, share, has)
		return
	}
	if r.Method == http.MethodDelete {
		f.deleteSnapshot(w, key, r.Header.Get("x-ms-snapshot"))
		return
	}
	switch r.Method {
	case http.MethodGet:
		if !has {
			armError(w, http.StatusNotFound, "ShareNotFound", "The specified share does not exist.")
			return
		}
		if r.URL.Query().Get("$expand") == "stats" {
			sh["properties"].(map[string]any)["shareUsageBytes"] = f.usage
		}
		writeJSON(w, http.StatusOK, sh)
	case http.MethodPut:
		if has {
			armError(w, http.StatusConflict, "ShareAlreadyExists", "The specified share already exists.")
			return
		}
		props, _ := body["properties"].(map[string]any)
		if props["enabledProtocols"] != "NFS" {
			armError(w, http.StatusBadRequest, "InvalidHeaderValue", "The value for one of the HTTP headers is not in the correct format.")
			return
		}
		// provisioned v1 premium shares (Premium_LRS, Premium_ZRS) take 100 GiB at least
		if quota, _ := props["shareQuota"].(float64); quota < 100 {
			armError(w, http.StatusBadRequest, "InvalidHeaderValue", "The value for one of the HTTP headers is not in the correct format.\nHeaderName:x-ms-share-quota")
			return
		}
		metadata, _ := props["metadata"].(map[string]any)
		f.shares[key] = f.shareBody(account, share, props["shareQuota"], metadata)
		f.created["share/"+key]++
		writeJSON(w, http.StatusCreated, f.shares[key])
	default:
		armError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "The requested method is not allowed.")
	}
}

// takeSnapshot answers a snapshot creation (PUT on the share with $expand=snapshots): 201 with the share and its
// snapshotTime. Each snapshot is a second after the previous one.
func (f *fakeARM) takeSnapshot(w http.ResponseWriter, account, share string, has bool) {
	if !has {
		armError(w, http.StatusNotFound, "ShareNotFound", "The specified share does not exist.")
		return
	}
	key := account + "/" + share
	f.nextSnap = f.nextSnap.Add(time.Second)
	at := f.nextSnap.Format(snapshotTimeLayout)
	f.snapshots[key] = append(f.snapshots[key], at)
	if f.onSnapshot != nil {
		f.onSnapshot(account, share, at)
	}
	body := f.shareBody(account, share, f.shares[key]["properties"].(map[string]any)["shareQuota"], nil)
	body["properties"].(map[string]any)["snapshotTime"] = at
	writeJSON(w, http.StatusCreated, body)
}

// deleteSnapshot answers the deletion of a share snapshot; 404 for one that doesn't exist.
func (f *fakeARM) deleteSnapshot(w http.ResponseWriter, key, at string) {
	for i, s := range f.snapshots[key] {
		if s == at {
			f.snapshots[key] = append(f.snapshots[key][:i], f.snapshots[key][i+1:]...)
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	armError(w, http.StatusNotFound, "ShareSnapshotNotFound", "The specified share snapshot does not exist.")
}

// serveShareList lists the shares of an account whose name starts with $filter, with their snapshots when $expand
// says so.
func (f *fakeARM) serveShareList(w http.ResponseWriter, r *http.Request, account string) {
	if r.Method != http.MethodGet {
		armError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "The requested method is not allowed.")
		return
	}
	value := []any{}
	for key, sh := range f.shares {
		acc, name, _ := strings.Cut(key, "/")
		if acc != account || !strings.HasPrefix(name, r.URL.Query().Get("$filter")) {
			continue
		}
		value = append(value, sh)
		if r.URL.Query().Get("$expand") != "snapshots" {
			continue
		}
		for _, at := range f.snapshots[key] {
			snap := f.shareBody(account, name, sh["properties"].(map[string]any)["shareQuota"], nil)
			snap["properties"].(map[string]any)["snapshotTime"] = at
			value = append(value, snap)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"value": value})
}
