// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package storage

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"forgejo.org/modules/setting"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Azurite's well-known development account
const azuriteAccountKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

func azuriteStorageConfig(t *testing.T, container, basePath string) *setting.Storage {
	t.Helper()
	endpoint := os.Getenv("TEST_AZURITE_URL")
	if endpoint == "" {
		t.Skip("TEST_AZURITE_URL not set")
	}
	return &setting.Storage{
		AzureBlobConfig: setting.AzureBlobStorageConfig{
			Endpoint:    "http://" + endpoint + "/devstoreaccount1/",
			AccountName: "devstoreaccount1",
			AccountKey:  azuriteAccountKey,
			Container:   container,
			BasePath:    basePath,
		},
	}
}

func TestAzureBlobStorageIterator(t *testing.T) {
	testStorageIterator(t, setting.AzureBlobStorageType, azuriteStorageConfig(t, "test-iterator", ""))
	testStorageIterator(t, setting.AzureBlobStorageType, azuriteStorageConfig(t, "test-iterator-base", "base/"))
}

func TestAzureBlobStorageObject(t *testing.T) {
	// a new container per run checks that a missing container is created
	s, err := NewStorage(setting.AzureBlobStorageType, azuriteStorageConfig(t, fmt.Sprintf("test-object-%d", time.Now().UnixNano()), "base/"))
	require.NoError(t, err)

	n, err := s.Save("x/test.txt", strings.NewReader("0123456789"), -1)
	require.NoError(t, err)
	assert.EqualValues(t, 10, n)

	fi, err := s.Stat("x/test.txt")
	require.NoError(t, err)
	assert.Equal(t, "test.txt", fi.Name())
	assert.EqualValues(t, 10, fi.Size())

	obj, err := s.Open("x/test.txt")
	require.NoError(t, err)
	defer obj.Close()
	buf := make([]byte, 2)
	_, err = obj.Seek(3, io.SeekStart)
	require.NoError(t, err)
	_, err = io.ReadFull(obj, buf)
	require.NoError(t, err)
	assert.Equal(t, "34", string(buf))
	_, err = obj.Seek(-2, io.SeekEnd)
	require.NoError(t, err)
	rest, err := io.ReadAll(obj)
	require.NoError(t, err)
	assert.Equal(t, "89", string(rest))
	_, err = obj.Seek(0, io.SeekStart)
	require.NoError(t, err)
	all, err := io.ReadAll(obj)
	require.NoError(t, err)
	assert.Equal(t, "0123456789", string(all))

	require.NoError(t, s.Delete("x/test.txt"))
	_, err = s.Stat("x/test.txt")
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = s.Open("x/test.txt")
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestAzureBlobStorageURL(t *testing.T) {
	s, err := NewStorage(setting.AzureBlobStorageType, azuriteStorageConfig(t, "test-url", "base/"))
	require.NoError(t, err)
	_, err = s.Save("x/test.txt", strings.NewReader("content"), 7)
	require.NoError(t, err)

	u, err := s.URL("x/test.txt", "a\r\nb\".txt", map[string][]string{
		"response-content-type":  {"text/plain"},
		"response-cache-control": {"public"},
	})
	require.NoError(t, err)
	q := u.Query()
	assert.Equal(t, "b", q.Get("sr"))
	assert.Equal(t, "r", q.Get("sp"))
	assert.Equal(t, `attachment; filename="ab\".txt"`, q.Get("rscd"))
	assert.Equal(t, "text/plain", q.Get("rsct"))
	assert.Empty(t, q.Get("rscc"))
	assert.Equal(t, "/devstoreaccount1/test-url/base/x/test.txt", u.Path)

	resp, err := http.Get(u.String())
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "content", string(body))
	assert.Equal(t, `attachment; filename="ab\".txt"`, resp.Header.Get("Content-Disposition"))
	assert.Equal(t, "text/plain", resp.Header.Get("Content-Type"))

	root, err := NewStorage(setting.AzureBlobStorageType, azuriteStorageConfig(t, "test-url", ""))
	require.NoError(t, err)
	_, err = root.URL("", "name", nil)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestAzureBlobCredential(t *testing.T) {
	tokenCred, sharedKey, err := newAzureBlobCredential(setting.AzureBlobStorageConfig{AccountName: "account"}, false)
	require.NoError(t, err)
	assert.Nil(t, sharedKey)
	assert.IsType(t, &azidentity.DefaultAzureCredential{}, tokenCred)

	tokenCred, sharedKey, err = newAzureBlobCredential(setting.AzureBlobStorageConfig{AccountName: "account", AccountKey: azuriteAccountKey}, false)
	require.NoError(t, err)
	assert.Nil(t, tokenCred)
	require.NotNil(t, sharedKey)
	assert.Equal(t, "account", sharedKey.AccountName())
}

func TestBackupsOffClusterImmutability(t *testing.T) {
	cfg := azuriteStorageConfig(t, fmt.Sprintf("test-offcluster-%d", time.Now().UnixNano()), "")

	// Azurite has no version-level immutability: refused, unless allowed with a warning
	_, err := NewBackupsOffCluster(t.Context(), cfg, false)
	require.ErrorContains(t, err, "has no version-level immutability")

	s, err := NewBackupsOffCluster(t.Context(), cfg, true)
	require.NoError(t, err)
	immutable, err := s.VersionLevelImmutable(t.Context())
	require.NoError(t, err)
	assert.False(t, immutable)

	// nothing holds a blob of a mutable container
	_, err = s.Save("a.bundle", strings.NewReader("x"), 1)
	require.NoError(t, err)
	until, err := s.RetainUntil(t.Context(), "a.bundle", time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, until.IsZero())
}

// TestBackupsOffClusterRetainUntil checks the retention of a container with version-level immutability against a
// fake blob service (Azurite has no immutability): a blob's own longer policy is kept, a shorter one is extended, a
// past date sets nothing, and the requests name the blob under the base path.
func TestBackupsOffClusterRetainUntil(t *testing.T) {
	const policyHeader = "x-ms-immutability-policy-until-date"
	var policy, set string
	var blobPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("restype") == "container":
			w.Header().Set("x-ms-immutable-storage-with-versioning-enabled", "true")
		case r.Method == http.MethodHead:
			blobPaths = append(blobPaths, r.URL.Path)
			if policy != "" {
				w.Header().Set(policyHeader, policy)
			}
		case r.Method == http.MethodPut && r.URL.Query().Get("comp") == "immutabilityPolicies":
			blobPaths = append(blobPaths, r.URL.Path)
			set = r.Header.Get(policyHeader)
			w.Header().Set(policyHeader, set)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	s, err := NewBackupsOffCluster(t.Context(), &setting.Storage{AzureBlobConfig: setting.AzureBlobStorageConfig{
		Endpoint: srv.URL + "/devstoreaccount1/", AccountName: "devstoreaccount1", AccountKey: azuriteAccountKey, Container: "c",
		BasePath: "backups_offcluster/",
	}}, false)
	require.NoError(t, err)
	const blobPath = "/devstoreaccount1/c/backups_offcluster/1/a.bundle"

	want := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)
	policy = want.Add(24 * time.Hour).Format(http.TimeFormat)
	until, err := s.RetainUntil(t.Context(), "1/a.bundle", want)
	require.NoError(t, err)
	assert.Equal(t, want.Add(24*time.Hour), until.UTC())
	assert.Empty(t, set, "a longer policy is left alone")
	assert.Equal(t, []string{blobPath}, blobPaths)

	policy = want.Add(-24 * time.Hour).Format(http.TimeFormat)
	until, err = s.RetainUntil(t.Context(), "1/a.bundle", want)
	require.NoError(t, err)
	assert.Equal(t, want, until)
	assert.Equal(t, want.Format(http.TimeFormat), set)
	assert.Equal(t, []string{blobPath, blobPath, blobPath}, blobPaths)

	// a retention that has ended already (an old bundle, a late retry): Azure takes no past date, and none is needed
	blobPaths, set = nil, ""
	past := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	until, err = s.RetainUntil(t.Context(), "1/a.bundle", past)
	require.NoError(t, err)
	assert.Equal(t, past, until)
	assert.Empty(t, blobPaths)
}

// TestBackupsOffClusterCredential checks that the off-cluster store signs in with managed identity, never with a
// client secret from the environment, which the default Azure credential would try first.
func TestBackupsOffClusterCredential(t *testing.T) {
	var tokenRequests []string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenRequests = append(tokenRequests, r.URL.Path)
		if r.Header.Get("X-Identity-Header") == "" {
			http.Error(w, "not a managed identity request", http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"access_token":"mi-token","expires_on":"%d","resource":"https://storage.azure.com","token_type":"Bearer"}`, time.Now().Add(time.Hour).Unix())
	}))
	defer idp.Close()
	t.Setenv("AZURE_TENANT_ID", "00000000-0000-0000-0000-000000000000")
	t.Setenv("AZURE_CLIENT_ID", "00000000-0000-0000-0000-000000000000")
	t.Setenv("AZURE_CLIENT_SECRET", strings.Repeat("x", 24))
	t.Setenv("AZURE_AUTHORITY_HOST", idp.URL+"/authority/")
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", "")
	t.Setenv("IDENTITY_ENDPOINT", idp.URL+"/msi/token")
	t.Setenv("IDENTITY_HEADER", "header")

	cred, _, err := newAzureBlobCredential(setting.AzureBlobStorageConfig{}, true)
	require.NoError(t, err)
	tok, err := cred.GetToken(t.Context(), policy.TokenRequestOptions{Scopes: []string{"https://storage.azure.com/.default"}})
	require.NoError(t, err)
	assert.Equal(t, "mi-token", tok.Token)
	assert.Equal(t, []string{"/msi/token"}, tokenRequests, "the client secret is never used")
}
