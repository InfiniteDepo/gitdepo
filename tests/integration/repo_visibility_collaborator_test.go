// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"net/http"
	"testing"

	auth_model "forgejo.org/models/auth"
	api "forgejo.org/modules/structs"
	"forgejo.org/tests"
)

// A read collaborator of a personal repository keeps read access when the
// repository changes visibility in either direction (#635).
func TestRepoVisibilityChangeKeepsCollaboratorAccess(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
	readerToken := getUserToken(t, "user5", auth_model.AccessTokenScopeAll)
	strangerToken := getUserToken(t, "user4", auth_model.AccessTokenScopeReadRepository)

	MakeRequest(t, NewRequestWithJSON(t, "PUT", "/api/v1/repos/user2/repo1/collaborators/user5",
		&api.AddCollaboratorOption{Permission: new("read")}).AddTokenAuth(token), http.StatusNoContent)

	setPrivate := func(private bool) {
		t.Helper()
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/repo1",
			&api.EditRepoOption{Private: &private}).AddTokenAuth(token), http.StatusOK)
	}
	check := func(readerStatus, strangerStatus int) {
		t.Helper()
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo1").AddTokenAuth(readerToken), readerStatus)
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo1").AddTokenAuth(strangerToken), strangerStatus)
		// Read access never becomes write access.
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/repo1/labels",
			&api.CreateLabelOption{Name: "x", Color: "#ffffff"}).AddTokenAuth(readerToken), http.StatusForbidden)
	}

	check(http.StatusOK, http.StatusOK)

	setPrivate(true)
	check(http.StatusOK, http.StatusNotFound)

	setPrivate(false)
	check(http.StatusOK, http.StatusOK)

	setPrivate(true)
	check(http.StatusOK, http.StatusNotFound)
}
