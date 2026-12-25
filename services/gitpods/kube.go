// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpods

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"forgejo.org/modules/json"
)

// Object is a Kubernetes object as JSON.
type Object = map[string]any

// Kind is a namespaced resource: its API path prefix and plural name.
type Kind struct {
	API, Resource string
}

var (
	PVCs        = Kind{"api/v1", "persistentvolumeclaims"}
	Services    = Kind{"api/v1", "services"}
	Deployments = Kind{"apis/apps/v1", "deployments"}
	Secrets     = Kind{"api/v1", "secrets"}
	HPAs        = Kind{"apis/autoscaling/v2", "horizontalpodautoscalers"}
	PDBs        = Kind{"apis/policy/v1", "poddisruptionbudgets"}
)

// Client is what the controller does in its namespace. Server-side apply makes Apply both a create and an update.
type Client interface {
	// Apply returns the object as the API server stored it, status included.
	Apply(ctx context.Context, kind Kind, name string, obj Object) (Object, error)
	// List returns the names of the objects of kind matching a label selector.
	List(ctx context.Context, kind Kind, selector string) ([]string, error)
	// Delete deletes an object; one that doesn't exist is no error.
	Delete(ctx context.Context, kind Kind, name string) error
	// Scale sets the replicas of a Deployment through its scale subresource, as its own field manager, so applying
	// the Deployment (which leaves replicas out) never changes them.
	Scale(ctx context.Context, name string, replicas int) error
}

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// restClient talks to the API server with the pod's service account, through the Kubernetes REST API.
type restClient struct {
	base      string // https://host:port
	namespace string
	tokenFile string
	http      *http.Client
}

// newInClusterClient returns a client for namespace with the service account of the pod it runs in.
func newInClusterClient(namespace string) (Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" || namespace == "" {
		return nil, errors.New("not running in a Kubernetes pod (no KUBERNETES_SERVICE_HOST or namespace)")
	}
	ca, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificate in the service account's ca.crt")
	}
	return &restClient{
		base:      "https://" + net.JoinHostPort(host, port),
		namespace: namespace,
		tokenFile: serviceAccountDir + "/token",
		http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	}, nil
}

func (c *restClient) url(kind Kind, name string, q url.Values) string {
	return c.subURL(kind, name, "", q)
}

// subURL is the URL of an object's subresource ("": the object).
func (c *restClient) subURL(kind Kind, name, subresource string, q url.Values) string {
	u := fmt.Sprintf("%s/%s/namespaces/%s/%s", c.base, kind.API, url.PathEscape(c.namespace), kind.Resource)
	if name != "" {
		u += "/" + url.PathEscape(name)
	}
	if subresource != "" {
		u += "/" + subresource
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (c *restClient) do(ctx context.Context, method, u, contentType string, body []byte) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	// bound service account tokens rotate: read the file for every request
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return nil, resp.StatusCode, fmt.Errorf("%s %s: %d %s", method, u, resp.StatusCode, bytes.TrimSpace(b[:min(len(b), 512)]))
	}
	return b, resp.StatusCode, nil
}

func (c *restClient) Apply(ctx context.Context, kind Kind, name string, obj Object) (Object, error) {
	body, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	b, status, err := c.do(ctx, http.MethodPatch, c.url(kind, name, url.Values{"fieldManager": {"gitdepo"}, "force": {"true"}}),
		"application/apply-patch+yaml", body)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("apply %s %s: not found", kind.Resource, name)
	}
	var stored Object
	return stored, json.Unmarshal(b, &stored)
}

func (c *restClient) List(ctx context.Context, kind Kind, selector string) ([]string, error) {
	b, status, err := c.do(ctx, http.MethodGet, c.url(kind, "", url.Values{"labelSelector": {selector}}), "", nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("list %s: not found", kind.Resource)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		names = append(names, item.Metadata.Name)
	}
	return names, nil
}

func (c *restClient) Delete(ctx context.Context, kind Kind, name string) error {
	_, _, err := c.do(ctx, http.MethodDelete, c.url(kind, name, url.Values{"propagationPolicy": {"Background"}}), "", nil)
	return err
}

func (c *restClient) Scale(ctx context.Context, name string, replicas int) error {
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"replicas": replicas}})
	if err != nil {
		return err
	}
	_, status, err := c.do(ctx, http.MethodPatch, c.subURL(Deployments, name, "scale", url.Values{"fieldManager": {"gitdepo-scale"}}),
		"application/merge-patch+json", body)
	if err == nil && status == http.StatusNotFound {
		err = fmt.Errorf("scale deployment %s: not found", name)
	}
	return err
}
