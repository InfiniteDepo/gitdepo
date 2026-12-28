// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"strings"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The admin API rebuilds, switches to and empties the index sets with the admin page's rules and audit entries,
// and lists them as the page shows them.
func TestAPIAdminCodeSearchIndexSets(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	twoCodeIndexSets(t)

	session := loginUser(t, "user1")
	token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteAdmin)
	readToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadAdmin)
	repoToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
	user2Token := getTokenForLoggedInUser(t, loginUser(t, "user2"), auth_model.AccessTokenScopeWriteAdmin)

	list := func(token string, status int) *api.CodeSearchIndexSets {
		t.Helper()
		resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/admin/code_search/sets").AddTokenAuth(token), status)
		if status != http.StatusOK {
			return nil
		}
		v := &api.CodeSearchIndexSets{}
		DecodeJSON(t, resp, v)
		return v
	}
	post := func(token, set, action string, status int) *api.CodeSearchIndexSet {
		t.Helper()
		resp := MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/sets/"+set+"/"+action).AddTokenAuth(token), status)
		if status >= 300 {
			return nil
		}
		v := &api.CodeSearchIndexSet{}
		DecodeJSON(t, resp, v)
		return v
	}
	// pageStates is what the admin page shows of each set: its state and whether it offers switch
	pageStates := func() map[string]string {
		t.Helper()
		doc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/admin/monitor/code_search"), http.StatusOK).Body)
		states := map[string]string{}
		for _, name := range []string{"blue", "green"} {
			row := doc.Find(`#code-search-sets [data-set="` + name + `"]`)
			states[name] = strings.ToLower(strings.Fields(row.Find(".set-state").Text())[0]) // "Active (searched)"
			if row.Find(`form[action$="/switch"]`).Length() > 0 {
				states[name] += " ready"
			}
		}
		return states
	}
	apiStates := func() map[string]string {
		t.Helper()
		states := map[string]string{}
		for _, s := range list(readToken, http.StatusOK).Sets {
			states[s.Name] = s.State
			if s.State == "idle" {
				states[s.Name] = "empty" // the page's word for it
			}
			if s.Ready {
				states[s.Name] += " ready"
			}
		}
		return states
	}

	sets := list(readToken, http.StatusOK)
	assert.False(t, sets.NoActiveSet)
	require.Len(t, sets.Sets, 2)
	assert.Equal(t, api.CodeSearchIndexSet{Name: "blue", State: "active", Pods: 1}, *sets.Sets[0])
	assert.Equal(t, api.CodeSearchIndexSet{Name: "green", State: "idle", Pods: 1}, *sets.Sets[1])
	assert.Equal(t, pageStates(), apiStates())

	since := auditMaxID(t)
	t.Run("refused", func(t *testing.T) {
		for _, action := range []string{"rebuild", "switch", "empty"} {
			post(user2Token, "green", action, http.StatusForbidden)
			post(readToken, "green", action, http.StatusForbidden)
			post(repoToken, "green", action, http.StatusForbidden)
			post(token, "purple", action, http.StatusNotFound)
		}
		list(user2Token, http.StatusForbidden)
		list(repoToken, http.StatusForbidden)
		post(token, "green", "paint", http.StatusNotFound)
		post(token, "green", "switch", http.StatusConflict) // not built
		post(token, "blue", "empty", http.StatusConflict)   // active
		post(token, "blue", "rebuild", http.StatusConflict) // active
		assert.Empty(t, auditActions(t, since, "admin.code_search.set_rebuild_started"), "a refused action is not recorded")
		assert.Empty(t, auditActions(t, since, "admin.code_search.set_switched"))
		assert.Empty(t, auditActions(t, since, "admin.code_search.set_emptied"))
	})

	t.Run("read-only maintenance", func(t *testing.T) {
		defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
		list(readToken, http.StatusOK)
		resp := MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/code_search/sets/green/rebuild").AddTokenAuth(token), NoExpectedStatus)
		assert.Equal(t, http.StatusServiceUnavailable, resp.Code)
		session.MakeRequest(t, NewRequest(t, "POST", "/admin/monitor/code_search/sets/green/rebuild"), http.StatusSeeOther)
		assertMaintenanceFlash(t, session)
		assert.Empty(t, auditActions(t, since, "admin.code_search.set_rebuild_started"), "refused in read-only mode, like the page")
	})

	green := post(token, "green", "rebuild", http.StatusAccepted)
	assert.Contains(t, []string{"clearing", "rebuilding"}, green.State, "a rebuild empties the set first")
	assert.Equal(t, "green", adminOne(t, since, "admin.code_search.set_rebuild_started").TargetName)
	require.Eventually(t, func() bool {
		_ = queue.GetManager().FlushAll(db.DefaultContext, 10*time.Second)
		sets, err := code_indexer.IndexSets(db.DefaultContext)
		return err == nil && sets[1].Ready()
	}, 60*time.Second, 100*time.Millisecond)
	assert.Equal(t, pageStates(), apiStates())
	assert.Contains(t, apiStates()["green"], "ready")

	green = post(token, "green", "switch", http.StatusOK)
	assert.Equal(t, "active", green.State)
	assert.Equal(t, "green", adminOne(t, since, "admin.code_search.set_switched").TargetName)
	assert.Equal(t, pageStates(), apiStates())

	post(token, "green", "empty", http.StatusConflict) // active now
	blue := post(token, "blue", "empty", http.StatusAccepted)
	assert.Equal(t, "blue", blue.Name)
	assert.Equal(t, "blue", adminOne(t, since, "admin.code_search.set_emptied").TargetName)
	require.Eventually(t, func() bool {
		sets, err := code_indexer.IndexSets(db.DefaultContext)
		return err == nil && sets[0].State == ""
	}, 30*time.Second, 100*time.Millisecond)
	assert.Equal(t, pageStates(), apiStates())

	t.Run("code search off", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, false)()
		list(token, http.StatusNotFound)
		for _, action := range []string{"rebuild", "switch", "empty"} {
			post(token, "blue", action, http.StatusNotFound)
		}
	})

	t.Run("one set", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Indexer.RepoSearchPodsGreen, nil)()
		assert.Empty(t, list(token, http.StatusOK).Sets)
		post(token, "blue", "rebuild", http.StatusNotFound)
	})
}
