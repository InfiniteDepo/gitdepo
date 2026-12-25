// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package notify sends backup and restore events to notification channels: email through the mailer, or an HTTP
// POST to any REST API.
package notify

import (
	"bytes"
	"errors"
	"strings"
	"text/template"
	"time"

	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
)

// Events a channel can be sent.
const (
	EventBackupFailed            = "backup.failed"
	EventBackupPartial           = "backup.partial"
	EventBackupMissed            = "backup.missed"
	EventBackupRecovered         = "backup.recovered"
	EventBackupSucceeded         = "backup.succeeded"
	EventRestoreFailed           = "restore.failed"
	EventRestoreCompleted        = "restore.completed"
	EventRestoreRehydrationReady = "restore.rehydration_ready"
	EventVerifyFailed            = "verify.failed"
	EventTest                    = "test"
)

// Events lists the events, in the order they are shown.
var Events = []string{
	EventBackupFailed, EventBackupPartial, EventBackupMissed, EventBackupRecovered, EventBackupSucceeded,
	EventRestoreFailed, EventRestoreCompleted, EventRestoreRehydrationReady, EventVerifyFailed, EventTest,
}

// Event is what a channel is sent; as JSON it is the default HTTP payload, and a payload template sees its fields
// (.Policy.Name, .Summary.ReposFailed, ...).
type Event struct {
	Event    string    `json:"event"`
	Instance string    `json:"instance"`
	Policy   Policy    `json:"policy"`
	Run      Run       `json:"run"`
	Summary  Summary   `json:"summary"`
	Failures []Failure `json:"failures"`
}

// Policy names the backup policy.
type Policy struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// Run is the run or restore job the event is about.
type Run struct {
	ID         int64      `json:"id"`
	Status     string     `json:"status"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	URL        string     `json:"url"`
}

// Summary counts the repositories of a run.
type Summary struct {
	ReposTotal     int64 `json:"repos_total"`
	ReposSucceeded int64 `json:"repos_succeeded"`
	ReposFailed    int64 `json:"repos_failed"`
	BytesUploaded  int64 `json:"bytes_uploaded"`
}

// Failure is one repository that failed.
type Failure struct {
	Repo  string `json:"repo"`
	Stage string `json:"stage"`
	Error string `json:"error"`
}

// maxFailures is the most failures an event carries; a run with more is counted in its summary.
const maxFailures = 100

func (e *Event) normalize() {
	if e.Instance == "" {
		e.Instance = strings.TrimSuffix(setting.AppURL, "/")
	}
	if e.Failures == nil {
		e.Failures = []Failure{}
	}
	if len(e.Failures) > maxFailures {
		e.Failures = e.Failures[:maxFailures]
	}
}

// templateData is what a payload template sees: the event, plus the channel's named secrets.
type templateData struct {
	Event
	Secrets map[string]string
}

var templateFuncs = template.FuncMap{
	// json writes a value as JSON, so that a name with a quote can't break the payload
	"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	},
}

// maxTemplate is the longest payload template.
const maxTemplate = 16 << 10

// maxPayload is the largest payload a template may render.
const maxPayload = 256 << 10

func parseTemplate(text string) (*template.Template, error) {
	if len(text) > maxTemplate {
		return nil, util.NewInvalidArgumentErrorf("the payload template is longer than %d bytes", maxTemplate)
	}
	t, err := template.New("payload").Option("missingkey=error").Funcs(templateFuncs).Parse(text)
	if err != nil {
		return nil, util.NewInvalidArgumentErrorf("payload template: %v", err)
	}
	return t, nil
}

// payload is the body sent for the event: the default JSON, or the template rendered with the secrets.
func payload(tmpl string, ev *Event, secrets map[string]string) ([]byte, error) {
	if tmpl == "" {
		return json.Marshal(ev)
	}
	t, err := parseTemplate(tmpl)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := t.Execute(&limitedWriter{w: &buf, n: maxPayload}, templateData{Event: *ev, Secrets: secrets}); err != nil {
		return nil, errTemplate
	}
	return buf.Bytes(), nil
}

// errTemplate is a template that fails to render. Its own error is not kept: it can quote a secret's value.
var errTemplate = errors.New("the payload template failed to render")

// sampleEvent is the event a template is checked against when it's saved, and the test notification.
func sampleEvent(event string) *Event {
	now := time.Now().UTC().Truncate(time.Second)
	ev := &Event{
		Event:   event,
		Policy:  Policy{ID: 0, Name: "test"},
		Run:     Run{Status: "test", StartedAt: &now, FinishedAt: &now},
		Summary: Summary{},
	}
	ev.normalize()
	return ev
}

// ValidateTemplate checks a payload template when it's saved: it must parse, render the sample event with the
// named secrets (and no other), and, for a JSON content type, render valid JSON.
func ValidateTemplate(tmpl, contentType string, secretNames []string) error {
	if tmpl == "" {
		return nil
	}
	secrets := make(map[string]string, len(secretNames))
	for _, n := range secretNames {
		secrets[n] = "secret"
	}
	b, err := payload(tmpl, sampleEvent(EventBackupFailed), secrets)
	if err != nil {
		if errors.Is(err, errTemplate) {
			return util.NewInvalidArgumentErrorf("the payload template fails on a sample event (unknown field or secret?)")
		}
		return err
	}
	if isJSON(contentType) && !json.Valid(b) {
		return util.NewInvalidArgumentErrorf("the payload template does not render valid JSON")
	}
	return nil
}

func isJSON(contentType string) bool {
	ct, _, _ := strings.Cut(contentType, ";")
	ct = strings.TrimSpace(strings.ToLower(ct))
	return ct == "application/json" || strings.HasSuffix(ct, "+json")
}

type limitedWriter struct {
	w *bytes.Buffer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.w.Len()+len(p) > l.n {
		return 0, errors.New("payload too large")
	}
	return l.w.Write(p)
}
