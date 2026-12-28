// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package externalsecret

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	secret_model "forgejo.org/models/secret"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/secret"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"

	"github.com/google/uuid"
)

// Cloud is an Azure cloud: where its service principals sign in and the domain of its vaults.
type Cloud struct {
	Authority, VaultSuffix, Audience string
}

// Clouds are the Azure clouds a connection can be in.
var Clouds = map[string]Cloud{
	"public": {"login.microsoftonline.com", "vault.azure.net", "api://AzureADTokenExchange"},
	"usgov":  {"login.microsoftonline.us", "vault.usgovcloudapi.net", "api://AzureADTokenExchangeUSGov"},
	"china":  {"login.chinacloudapi.cn", "vault.azure.cn", "api://AzureADTokenExchangeChina"},
}

const keyVaultAPIVersion = "7.4"

var (
	vaultNamePattern = regexp.MustCompile(`^[a-z0-9-]{3,24}$`)
	azureIDPattern   = regexp.MustCompile(`^[0-9A-Za-z.-]{1,64}$`)

	ErrInvalidConnection = util.NewInvalidArgumentErrorf("invalid Azure connection")
)

// NormalizeVault returns the vault URI as stored ("https://<name>.<vault domain of the cloud>"), or an error for
// anything else: another host, a port, a path, a query or credentials.
func NormalizeVault(cloud, uri string) (string, error) {
	c, ok := Clouds[cloud]
	u, err := url.Parse(strings.TrimSpace(uri))
	if !ok || err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", ErrInvalidConnection
	}
	name, ok := strings.CutSuffix(strings.ToLower(u.Hostname()), "."+c.VaultSuffix)
	if !ok || !vaultNamePattern.MatchString(name) {
		return "", ErrInvalidConnection
	}
	return "https://" + name + "." + c.VaultSuffix, nil
}

// ValidTenantID tells if id can be a tenant: it is a segment of the sign-in URL's path, so never "." or "..".
func ValidTenantID(id string) bool {
	return azureIDPattern.MatchString(id) && id != "." && id != ".."
}

// ValidateConnection checks the fields of c and normalizes its vaults.
func ValidateConnection(c *secret_model.AzureConnection) error {
	if _, ok := Clouds[c.Cloud]; !ok || !ValidTenantID(c.TenantID) || !azureIDPattern.MatchString(c.ClientID) || strings.TrimSpace(c.Name) == "" || len(c.Name) > 64 || len(c.Vaults) == 0 || len(c.Vaults) > 50 {
		return ErrInvalidConnection
	}
	vaults := make([]string, 0, len(c.Vaults))
	for _, v := range c.Vaults {
		n, err := NormalizeVault(c.Cloud, v)
		if err != nil {
			return err
		}
		if !slices.Contains(vaults, n) {
			vaults = append(vaults, n)
		}
	}
	c.Vaults = vaults
	return nil
}

// SignAssertion signs the claims of a workload identity federation client assertion with the key of the Actions ID
// tokens, whose issuer Azure is told to trust. services/actions sets it.
var SignAssertion func(claims map[string]any) (string, error)

// FederationIssuer is the issuer of the client assertions, the same as that of the Actions ID tokens.
func FederationIssuer() string { return strings.TrimSuffix(setting.AppURL, "/") + "/api/actions" }

// FederationSubject is the subject of the client assertions of connection id. ID tokens of jobs always start with
// "repo:", so no job can get a token Azure would take for the connection.
func FederationSubject(id int64) string { return fmt.Sprintf("gitdepo-server:azure-connection:%d", id) }

type azureKeyVault struct{}

func (azureKeyVault) Resolve(ctx context.Context, s *Session, ref *secret_model.Reference) (Resolved, error) {
	conn, err := secret_model.GetAzureConnection(ctx, ref.ConnectionID)
	if err != nil {
		if !errors.Is(err, secret_model.ErrConnectionNotFound) {
			log.Error("load Azure connection %d: %v", ref.ConnectionID, err)
		}
		return Resolved{}, fail(ReasonConnection)
	}
	if !slices.Contains(conn.Vaults, ref.Vault) || !secret_model.ValidVaultSecretName(ref.Name) || !secret_model.ValidVaultVersion(ref.Version) {
		return Resolved{}, fail(ReasonConnection)
	}
	if _, err := NormalizeVault(conn.Cloud, ref.Vault); err != nil {
		return Resolved{}, fail(ReasonConnection)
	}
	token, err := s.azureToken(ctx, conn)
	if err != nil {
		return Resolved{}, err
	}
	status, body, err := getSecret(ctx, token, ref.Vault, ref.Name, ref.Version)
	if err != nil {
		return Resolved{}, err
	}
	switch {
	case status == http.StatusNotFound:
		return Resolved{}, fail(ReasonNotFound)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Resolved{}, fail(ReasonForbidden)
	case status != http.StatusOK:
		log.Warn("Key Vault %s answered %d for a secret of connection %d", ref.Vault, status, conn.ID)
		return Resolved{}, fail(ReasonError)
	}
	var out struct {
		Value *string `json:"value"`
		ID    string  `json:"id"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Value == nil {
		return Resolved{}, fail(ReasonError)
	}
	r := Resolved{Value: *out.Value}
	if out.ID != "" {
		r.Version = path.Base(out.ID)
	}
	return r, nil
}

func getSecret(ctx context.Context, token, vault, name, version string) (int, []byte, error) {
	u := vault + "/secrets/" + name
	if version != "" {
		u += "/" + version
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u+"?api-version="+keyVaultAPIVersion, nil)
	if err != nil {
		return 0, nil, fail(ReasonError)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return do(req)
}

// azureToken signs the connection in for Key Vault, once per session.
func (s *Session) azureToken(ctx context.Context, conn *secret_model.AzureConnection) (string, error) {
	if t, ok := s.tokens[conn.ID]; ok {
		return t, nil
	}
	if !ValidTenantID(conn.TenantID) { // a row from before the check
		return "", fail(ReasonSignIn)
	}
	cloud := Clouds[conn.Cloud]
	form := url.Values{
		"grant_type": {"client_credentials"},
		"client_id":  {conn.ClientID},
		"scope":      {"https://" + cloud.VaultSuffix + "/.default"},
	}
	if conn.ClientSecret != "" {
		v, err := secret.DecryptSecret(setting.SecretKey, conn.ClientSecret)
		if err != nil {
			log.Error("decrypt the client secret of Azure connection %d: %v", conn.ID, err)
			return "", fail(ReasonSignIn)
		}
		form.Set("client_secret", v)
	} else {
		if SignAssertion == nil {
			return "", fail(ReasonSignIn)
		}
		now := time.Now()
		assertion, err := SignAssertion(map[string]any{
			"iss": FederationIssuer(), "sub": FederationSubject(conn.ID), "aud": cloud.Audience,
			"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "jti": uuid.NewString(),
		})
		if err != nil {
			log.Error("sign the client assertion of Azure connection %d: %v", conn.ID, err)
			return "", fail(ReasonSignIn)
		}
		form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
		form.Set("client_assertion", assertion)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+cloud.Authority+"/"+url.PathEscape(conn.TenantID)+"/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", fail(ReasonSignIn)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	status, body, err := do(req)
	if err != nil {
		return "", err
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &out) != nil || out.AccessToken == "" {
		log.Warn("Azure sign-in of connection %d answered %d", conn.ID, status)
		return "", fail(ReasonSignIn)
	}
	s.tokens[conn.ID] = out.AccessToken
	return out.AccessToken, nil
}

// TestConnection signs the connection in and asks each of its vaults for a secret that doesn't exist: "not found"
// means the vault answers the connection. It returns a reason code per vault ("" = ok), or the sign-in failure.
func TestConnection(ctx context.Context, conn *secret_model.AzureConnection) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	s := NewSession()
	token, err := s.azureToken(ctx, conn)
	if err != nil {
		return nil, err
	}
	result := make(map[string]string, len(conn.Vaults))
	for _, v := range conn.Vaults {
		status, _, err := getSecret(ctx, token, v, "gitdepo-connection-test-"+strings.ReplaceAll(uuid.NewString(), "-", ""), "")
		switch {
		case err != nil:
			result[v] = Reason(err)
		case status == http.StatusNotFound || status == http.StatusOK:
			result[v] = ""
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			result[v] = ReasonForbidden
		default:
			result[v] = ReasonError
		}
	}
	return result, nil
}
