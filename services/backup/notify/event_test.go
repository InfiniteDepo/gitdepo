// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func failedEvent() Event {
	started := time.Date(2026, 10, 4, 2, 0, 0, 0, time.UTC)
	finished := started.Add(17*time.Minute + 31*time.Second)
	return Event{
		Event:    EventBackupFailed,
		Policy:   Policy{ID: 3, Name: `nightly-"platform"`},
		Run:      Run{ID: 1842, Status: "failed", StartedAt: &started, FinishedAt: &finished, URL: "https://git.example.com/-/admin/backups/runs/1842"},
		Summary:  Summary{ReposTotal: 42, ReposSucceeded: 40, ReposFailed: 2, BytesUploaded: 73400320},
		Failures: []Failure{{Repo: "payments/ledger", Stage: "upload", Error: "storage: 403"}},
	}
}

func TestDefaultPayload(t *testing.T) {
	defer test.MockVariableValue(&setting.AppURL, "https://git.example.com/")()
	ev := failedEvent()
	ev.normalize()
	b, err := payload("", "", &ev, nil)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"event": "backup.failed",
		"instance": "https://git.example.com",
		"policy": {"id": 3, "name": "nightly-\"platform\""},
		"run": {"id": 1842, "status": "failed", "started_at": "2026-10-04T02:00:00Z", "finished_at": "2026-10-04T02:17:31Z",
			"url": "https://git.example.com/-/admin/backups/runs/1842"},
		"summary": {"repos_total": 42, "repos_succeeded": 40, "repos_failed": 2, "bytes_uploaded": 73400320},
		"failures": [{"repo": "payments/ledger", "stage": "upload", "error": "storage: 403"}]
	}`, string(b))

	// no failures is an empty list, not null
	ev = Event{Event: EventBackupSucceeded}
	ev.normalize()
	b, err = payload("", "", &ev, nil)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"failures":[]`)
}

func TestTemplatePayload(t *testing.T) {
	ev := failedEvent()
	ev.normalize()
	tmpl := `{"routing_key":"{{.Secrets.routing_key}}","summary":"backup {{.Policy.Name}} failed ({{.Summary.ReposFailed}} repos)","policy":{{json .Policy}},"name":{{json .Policy.Name}}}`
	b, err := payload(tmpl, "application/json", &ev, map[string]string{"routing_key": `rk-"1`})
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(b, &got))
	assert.Equal(t, map[string]any{
		"routing_key": `rk-"1`, "summary": `backup nightly-"platform" failed (2 repos)`,
		"policy": map[string]any{"id": float64(3), "name": `nightly-"platform"`}, "name": `nightly-"platform"`,
	}, got)

	// other content types see the texts as they are
	b, err = payload(`{{json (printf "backup %s" .Policy.Name)}} {{(index .Failures 0).Repo}}`, "text/plain", &ev, nil)
	require.NoError(t, err)
	assert.Equal(t, `"backup nightly-\"platform\"" payments/ledger`, string(b))

	// a render error never carries the template's or a secret's text
	_, err = payload(`{{.Secrets.missing}}`, "", &ev, map[string]string{"routing_key": "rk-1"})
	require.ErrorIs(t, err, errTemplate)
	assert.NotContains(t, err.Error(), "rk-1")
}

// A text can't add a key to a JSON payload, and what doesn't render JSON is refused when sent.
func TestTemplateJSONInjection(t *testing.T) {
	ev := failedEvent()
	ev.Policy.Name = `x","routing_key":"attacker`
	ev.Failures[0].Error = "a\"b\n</script>"
	ev.normalize()
	b, err := payload(`{"routing_key":"{{.Secrets.k}}","policy":"{{.Policy.Name}}","e":"{{range .Failures}}{{.Error}}{{end}}"}`,
		"application/json", &ev, map[string]string{"k": `rk","x":"y`})
	require.NoError(t, err)
	var got map[string]string
	require.NoError(t, json.Unmarshal(b, &got))
	assert.Equal(t, map[string]string{"routing_key": `rk","x":"y`, "policy": `x","routing_key":"attacker`, "e": "a\"b\n</script>"}, got)

	_, err = payload(`{"n":{{.Summary.ReposFailed}}`, "application/json", &ev, nil)
	require.ErrorIs(t, err, errNotJSON)
}

// A template's time is bounded: no template calls, and range only over the failures, not nested.
func TestTemplateBounds(t *testing.T) {
	for _, tmpl := range []string{
		`{{range 1000000000}}x{{end}}`,
		`{{range $i := 1000000000}}x{{end}}`,
		`{{define "a"}}{{template "a"}}{{end}}{{template "a"}}`,
		`{{block "a" .}}x{{end}}`,
		`{{template "payload" .}}`,
		`{{range .Failures}}{{range $.Failures}}x{{end}}{{end}}`,
		`{{if true}}{{range .Failures}}{{with .}}{{range $.Failures}}x{{end}}{{end}}{{end}}{{end}}`,
		`{{range .Policy.Name}}x{{end}}`,
		`{{$f := .Failures}}{{range $f}}x{{end}}`,
		`{{range slice .Failures 0}}x{{end}}`,
	} {
		require.ErrorIs(t, CheckTemplate(tmpl), util.ErrInvalidArgument, tmpl)
		require.ErrorIs(t, ValidateTemplate(tmpl, "text/plain", nil), util.ErrInvalidArgument, tmpl)
	}
	for _, tmpl := range []string{
		`{{range .Failures}}{{.Repo}}{{else}}none{{end}}`,
		`{{range $i, $f := $.Failures}}{{if $i}},{{end}}{{$f.Repo}}{{end}}`,
		`{{with .Policy}}{{.Name}}{{end}}{{range .Failures}}{{if .Error}}{{.Error}}{{end}}{{end}}`,
	} {
		require.NoError(t, ValidateTemplate(tmpl, "text/plain", nil), tmpl)
	}
}

// The texts of an event are capped, and so is the stored event.
func TestEventLimits(t *testing.T) {
	ev := failedEvent()
	long := strings.Repeat("é", maxText) // two bytes each
	ev.Failures = nil
	for range maxFailures + 10 {
		ev.Failures = append(ev.Failures, Failure{Repo: long, Stage: "upload", Error: long + "\xff"})
	}
	data, err := ev.encode()
	require.NoError(t, err)
	assert.LessOrEqual(t, len(data), maxData)
	assert.True(t, utf8.ValidString(data))
	var got Event
	require.NoError(t, json.Unmarshal([]byte(data), &got))
	require.NotEmpty(t, got.Failures)
	assert.Less(t, len(got.Failures), maxFailures)
	assert.Len(t, got.Failures[0].Repo, maxText)
	assert.Len(t, got.Failures[0].Error, maxText)
}

func TestValidateTemplate(t *testing.T) {
	ok := []struct{ tmpl, ct string }{
		{"", "application/json"},
		{`{"key":"{{.Secrets.key}}","n":{{.Summary.ReposFailed}}}`, "application/json"},
		{`policy {{.Policy.Name}} failed`, "text/plain"},
	}
	for _, c := range ok {
		require.NoError(t, ValidateTemplate(c.tmpl, c.ct, []string{"key"}), c.tmpl)
	}
	bad := []struct{ tmpl, ct string }{
		{`{{.Policy.Name`, "text/plain"},                  // does not parse
		{`{{.Nope}}`, "text/plain"},                       // unknown field
		{`{{.Secrets.other}}`, "text/plain"},              // unknown secret
		{`policy {{.Policy.Name}}`, "application/json"},   // not JSON
		{`{"a":"{{.Policy.Name}}"`, "application/x+json"}, // not JSON either
		{string(make([]byte, maxTemplate+1)), "text/plain"},
	}
	for _, c := range bad {
		err := ValidateTemplate(c.tmpl, c.ct, []string{"key"})
		assert.ErrorIs(t, err, util.ErrInvalidArgument, c.tmpl)
	}
}
