// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpods

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRESTClient(t *testing.T) {
	type call struct{ method, uri, contentType, auth, body string }
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, call{r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), r.Header.Get("Authorization"), string(b)})
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"git-p-1"}},{"metadata":{"name":"git-p-2"}}]}`))
		case http.MethodDelete:
			w.WriteHeader(http.StatusNotFound) // already gone
		case http.MethodPatch:
			if r.URL.Path == "/api/v1/namespaces/ns/services/forbidden" {
				http.Error(w, `{"reason":"Forbidden"}`, http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"kind":"Deployment","status":{"phase":"Bound"}}`))
		}
	}))
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("sa-token\n"), 0o600))
	c := &restClient{base: srv.URL, namespace: "ns", tokenFile: tokenFile, http: srv.Client()}

	stored, err := c.Apply(t.Context(), Deployments, "git-p-1", Object{"kind": "Deployment"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"phase": "Bound"}, stored["status"], "the object as the API server stored it")
	names, err := c.List(t.Context(), Deployments, "a=b,c=d")
	require.NoError(t, err)
	assert.Equal(t, []string{"git-p-1", "git-p-2"}, names)
	require.NoError(t, c.Delete(t.Context(), PVCs, "p-1"))
	_, err = c.Apply(t.Context(), Services, "forbidden", Object{})
	require.ErrorContains(t, err, "403")
	require.NoError(t, c.Scale(t.Context(), "git-p-1", 0))

	assert.Equal(t, []call{
		{"PATCH", "/apis/apps/v1/namespaces/ns/deployments/git-p-1?fieldManager=gitdepo&force=true", "application/apply-patch+yaml", "Bearer sa-token", `{"kind":"Deployment"}`},
		{"GET", "/apis/apps/v1/namespaces/ns/deployments?labelSelector=a%3Db%2Cc%3Dd", "", "Bearer sa-token", ""},
		{"DELETE", "/api/v1/namespaces/ns/persistentvolumeclaims/p-1?propagationPolicy=Background", "", "Bearer sa-token", ""},
		{"PATCH", "/api/v1/namespaces/ns/services/forbidden?fieldManager=gitdepo&force=true", "application/apply-patch+yaml", "Bearer sa-token", `{}`},
		// the replicas only through the scale subresource, as another field manager than the apply
		{"PATCH", "/apis/apps/v1/namespaces/ns/deployments/git-p-1/scale?fieldManager=gitdepo-scale", "application/merge-patch+json", "Bearer sa-token", `{"spec":{"replicas":0}}`},
	}, calls)
}
