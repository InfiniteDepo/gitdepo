// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	asymkey_model "forgejo.org/models/asymkey"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/routers/api/v1/permissions"
	"forgejo.org/routers/api/v1/repo"
	"forgejo.org/routers/api/v1/utils"
	asymkey_service "forgejo.org/services/asymkey"
	"forgejo.org/services/context"

	"golang.org/x/crypto/ssh"
)

func toSSHKey(key *asymkey_model.PublicKey) *SSHKey {
	out := &SSHKey{
		ID:          key.ID,
		Text:        key.Content,
		Label:       key.Name,
		CreatedDate: int64(key.CreatedUnix) * 1000,
		Fingerprint: strings.TrimPrefix(key.Fingerprint, "SHA256:"),
	}
	if keyType, length, err := asymkey_model.SSHNativeParsePublicKey(key.Content); err == nil {
		out.AlgorithmType, out.BitLength = strings.ToUpper(keyType), length
	}
	if key.ExpiresUnix > key.CreatedUnix {
		out.ExpiryDays = (int64(key.ExpiresUnix-key.CreatedUnix) + 86399) / 86400
	}
	if key.HasUsed {
		out.LastAuthenticated = strconv.FormatInt(int64(key.UpdatedUnix)*1000, 10)
	}
	return out
}

// scopeLevel is the token scope level of the request's method.
func scopeLevel(ctx *context.APIContext) auth_model.AccessTokenScopeLevel {
	if ctx.Req.Method == http.MethodGet {
		return auth_model.Read
	}
	return auth_model.Write
}

// othersKeys checks that the caller may manage another user's SSH keys: a site administrator with a token of the
// admin scope, as the native admin key API. On false it has answered.
func othersKeys(ctx *context.APIContext) bool {
	if !ctx.IsUserSiteAdmin() {
		ctx.Error(http.StatusForbidden, "", "Only site administrators can manage the SSH keys of another user.")
		return false
	}
	permissions.TokenRequiresScopes(ctx, []auth_model.AccessTokenScopeCategory{auth_model.AccessTokenScopeCategoryAdmin}, scopeLevel(ctx))
	return !ctx.Written()
}

// keysOwner is the user whose keys the request names (`user`, else `userName`), else the caller; on false it has
// answered.
func keysOwner(ctx *context.APIContext) (*user_model.User, bool) {
	doer := ctx.Doer()
	if ctx.Req.Method != http.MethodGet && user_model.IsFeatureDisabledWithLoginType(doer, setting.UserFeatureManageSSHKeys) {
		ctx.Error(http.StatusForbidden, "", "Managing SSH keys is disabled for your account.")
		return nil, false
	}
	name := ctx.FormTrim("user")
	if name == "" {
		name = ctx.FormTrim("userName")
	}
	if name == "" || strings.EqualFold(name, doer.Name) {
		// the Actions user and the identities of organization, project and repository tokens have no keys
		if !doer.IsIndividual() {
			ctx.Error(http.StatusForbidden, "", "Only users have SSH keys.")
			return nil, false
		}
		return doer, true
	}
	if !othersKeys(ctx) {
		return nil, false
	}
	u, err := user_model.GetUserByName(ctx, name)
	if err != nil && !user_model.IsErrUserNotExist(err) {
		serverError(ctx, "GetUserByName", err)
		return nil, false
	}
	if err != nil || !u.IsIndividual() {
		writeNotFound(ctx, exNoSuchUser, fmt.Sprintf("User %s does not exist.", name))
		return nil, false
	}
	return u, true
}

func userKeys(ownerID int64) asymkey_model.FindPublicKeyOptions {
	return asymkey_model.FindPublicKeyOptions{OwnerID: ownerID, KeyTypes: []asymkey_model.KeyType{asymkey_model.KeyTypeUser}}
}

// ListSSHKeys answers the SSH keys of the caller, or of the user named by a site administrator, oldest first.
func ListSSHKeys(ctx *context.APIContext) {
	owner, ok := keysOwner(ctx)
	if !ok {
		return
	}
	start, limit := pageParams(ctx)
	keys := make([]*asymkey_model.PublicKey, 0, limit+1)
	if err := db.GetEngine(ctx).Where(userKeys(owner.ID).ToConds()).OrderBy("id").Limit(limit+1, start).Find(&keys); err != nil {
		serverError(ctx, "FindPublicKeys", err)
		return
	}
	values := make([]*SSHKey, 0, len(keys))
	for _, k := range keys {
		values = append(values, toSSHKey(k))
	}
	ctx.JSON(http.StatusOK, newPage(values, start, limit))
}

// sshKeyRequest is the part of RestSshKey an add reads.
type sshKeyRequest struct {
	Text       string `json:"text"`
	Label      string `json:"label"`
	ExpiryDays int    `json:"expiryDays"`
}

const (
	maxKeyLabel   = 255   // caps a key's label, which is stored as its name
	maxExpiryDays = 36500 // caps expiryDays (100 years)
)

// defaultKeyLabel is the label of a key added without one: as in Bitbucket, the comment of the checked key line, else
// (an SSH2 block, whose headers the native check drops, or a comment too long or already naming another key of the
// owner) the key's fingerprint.
func defaultKeyLabel(ctx *context.APIContext, ownerID int64, content string) (string, error) {
	_, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(content))
	if err != nil {
		return "", err
	}
	if comment = strings.TrimSpace(comment); comment != "" && len(comment) <= maxKeyLabel {
		taken, err := db.GetEngine(ctx).Exist(&asymkey_model.PublicKey{OwnerID: ownerID, Name: comment})
		if err != nil || !taken {
			return comment, err
		}
	}
	return asymkey_model.CalcFingerprint(content)
}

// AddSSHKey adds an SSH key to the caller, or to the user named by a site administrator, through the native key
// checks: key validation, the credential expiry policy, the fingerprint check and the audit log.
func AddSSHKey(ctx *context.APIContext) {
	owner, ok := keysOwner(ctx)
	if !ok {
		return
	}
	var req sshKeyRequest
	if !readJSON(ctx, &req) {
		return
	}
	content, err := asymkey_model.CheckPublicKeyString(req.Text)
	if err != nil {
		repo.HandleCheckKeyStringError(ctx, err)
		return
	}
	label := strings.TrimSpace(req.Label)
	if label == "" {
		if label, err = defaultKeyLabel(ctx, owner.ID, content); err != nil {
			serverError(ctx, "defaultKeyLabel", err)
			return
		}
	} else if len(label) > maxKeyLabel {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("The label is longer than %d bytes.", maxKeyLabel))
		return
	}
	if req.ExpiryDays < 0 || req.ExpiryDays > maxExpiryDays {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("expiryDays must be between 0 and %d.", maxExpiryDays))
		return
	}
	var expiresAt *time.Time
	if req.ExpiryDays > 0 {
		t := time.Now().AddDate(0, 0, req.ExpiryDays)
		expiresAt = &t
	}
	expires, ok := utils.ValidateExpiry(ctx, setting.SSHKeyExpiry, expiresAt)
	if !ok {
		return
	}
	key, err := asymkey_model.AddPublicKey(ctx, owner.ID, label, content, 0, expires)
	if err != nil {
		repo.HandleAddKeyError(ctx, err)
		return
	}
	ctx.JSON(http.StatusCreated, toSSHKey(key))
}

// sshKey loads the user key `{keyId}`: the caller's own, or any user's for a site administrator. Another user's key
// answers like a missing one; on false it has answered.
func sshKey(ctx *context.APIContext) (*asymkey_model.PublicKey, bool) {
	id := ctx.Params("keyId")
	key, err := asymkey_model.GetPublicKeyByID(ctx, ctx.ParamsInt64("keyId"))
	if err != nil && !asymkey_model.IsErrKeyNotExist(err) {
		serverError(ctx, "GetPublicKeyByID", err)
		return nil, false
	}
	if err != nil || key.Type != asymkey_model.KeyTypeUser || (key.OwnerID != ctx.Doer().ID && !ctx.IsUserSiteAdmin()) {
		writeNotFound(ctx, exNoSuchEntity, fmt.Sprintf("SSH key %s does not exist.", id))
		return nil, false
	}
	if key.OwnerID != ctx.Doer().ID && !othersKeys(ctx) {
		return nil, false
	}
	return key, true
}

// GetSSHKey answers one SSH key.
func GetSSHKey(ctx *context.APIContext) {
	if key, ok := sshKey(ctx); ok {
		ctx.JSON(http.StatusOK, toSSHKey(key))
	}
}

// deleteKey deletes a key through the native key delete; on false it has answered. As in the native API, a user
// can't delete their own key that a login source manages.
func deleteKey(ctx *context.APIContext, key *asymkey_model.PublicKey) bool {
	if key.OwnerID == ctx.Doer().ID {
		managed, err := asymkey_model.PublicKeyIsExternallyManaged(ctx, key.ID)
		if err != nil {
			serverError(ctx, "PublicKeyIsExternallyManaged", err)
			return false
		} else if managed {
			ctx.Error(http.StatusForbidden, "", "SSH Key is externally managed for this user")
			return false
		}
	}
	if err := asymkey_service.DeletePublicKey(ctx, ctx.Doer(), key.ID); err != nil {
		serverError(ctx, "DeletePublicKey", err)
		return false
	}
	return true
}

// DeleteSSHKey deletes one SSH key.
func DeleteSSHKey(ctx *context.APIContext) {
	if user_model.IsFeatureDisabledWithLoginType(ctx.Doer(), setting.UserFeatureManageSSHKeys) {
		ctx.Error(http.StatusForbidden, "", "Managing SSH keys is disabled for your account.")
		return
	}
	if key, ok := sshKey(ctx); ok && deleteKey(ctx, key) {
		ctx.Status(http.StatusNoContent)
	}
}

// DeleteSSHKeys deletes every SSH key of the caller, or of the user named by a site administrator. Keys a login
// source manages stay, as the caller can't delete them one by one either.
func DeleteSSHKeys(ctx *context.APIContext) {
	owner, ok := keysOwner(ctx)
	if !ok {
		return
	}
	keys, err := db.Find[asymkey_model.PublicKey](ctx, userKeys(owner.ID))
	if err != nil {
		serverError(ctx, "FindPublicKeys", err)
		return
	}
	for _, key := range keys {
		if owner.ID == ctx.Doer().ID && key.LoginSourceID != 0 {
			if managed, err := asymkey_model.PublicKeyIsExternallyManaged(ctx, key.ID); err != nil {
				serverError(ctx, "PublicKeyIsExternallyManaged", err)
				return
			} else if managed {
				continue
			}
		}
		if !deleteKey(ctx, key) {
			return
		}
	}
	ctx.Status(http.StatusNoContent)
}
