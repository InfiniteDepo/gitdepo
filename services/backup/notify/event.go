// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package notify sends backup and restore events to notification channels: email through the mailer, or an HTTP
// POST to any REST API.
package notify

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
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

// Limits of an event: the most failures it carries (a run with more is counted in its summary), the longest text
// of a field, and the longest event as stored (a MySQL TEXT holds 65535 bytes).
const (
	maxFailures = 100
	maxText     = 1 << 10
	maxData     = 60000
)

// capText cuts s to n bytes at a rune boundary.
func capText(s string) string {
	if len(s) <= maxText {
		return s
	}
	return strings.ToValidUTF8(s[:maxText], "")
}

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
	e.Event, e.Instance, e.Policy.Name = capText(e.Event), capText(e.Instance), capText(e.Policy.Name)
	e.Run.Status, e.Run.URL = capText(e.Run.Status), capText(e.Run.URL)
	for i := range e.Failures {
		f := &e.Failures[i]
		f.Repo, f.Stage, f.Error = capText(f.Repo), capText(f.Stage), capText(f.Error)
	}
}

// encode is the event as stored in a delivery: normalized, with failures left out until it fits.
func (e *Event) encode() (string, error) {
	e.normalize()
	for {
		b, err := json.Marshal(e)
		if err != nil || len(b) <= maxData || len(e.Failures) == 0 {
			return string(b), err
		}
		e.Failures = e.Failures[:len(e.Failures)/2]
	}
}

// jsonText is a string already escaped for the inside of a JSON string. For a JSON content type, a template sees
// every text as jsonText, so that a value with a quote can't add a key; the json function still writes it right.
type jsonText string

func (t jsonText) MarshalJSON() ([]byte, error) { return []byte(`"` + string(t) + `"`), nil }

func escape(s string) jsonText {
	b, _ := json.Marshal(s)
	return jsonText(b[1 : len(b)-1])
}

// templateData is what a payload template sees: the event's fields by name, and the channel's named secrets. The
// texts are strings, or jsonText for a JSON content type; every field means the same in both, and as JSON the data
// is the default payload.
type templateData[T ~string] struct {
	Event    T `json:"event"`
	Instance T `json:"instance"`
	Policy   struct {
		ID   int64 `json:"id"`
		Name T     `json:"name"`
	} `json:"policy"`
	Run struct {
		ID         int64      `json:"id"`
		Status     T          `json:"status"`
		StartedAt  *time.Time `json:"started_at"`
		FinishedAt *time.Time `json:"finished_at"`
		URL        T          `json:"url"`
	} `json:"run"`
	Summary  Summary              `json:"summary"`
	Failures []templateFailure[T] `json:"failures"`
	Secrets  map[string]T         `json:"-"`
}

type templateFailure[T ~string] struct {
	Repo  T `json:"repo"`
	Stage T `json:"stage"`
	Error T `json:"error"`
}

func newTemplateData[T ~string](ev *Event, secrets map[string]string, text func(string) T) *templateData[T] {
	d := &templateData[T]{
		Event: text(ev.Event), Instance: text(ev.Instance), Summary: ev.Summary,
		Failures: make([]templateFailure[T], 0, len(ev.Failures)), Secrets: make(map[string]T, len(secrets)),
	}
	d.Policy.ID, d.Policy.Name = ev.Policy.ID, text(ev.Policy.Name)
	d.Run.ID, d.Run.Status, d.Run.URL = ev.Run.ID, text(ev.Run.Status), text(ev.Run.URL)
	d.Run.StartedAt, d.Run.FinishedAt = ev.Run.StartedAt, ev.Run.FinishedAt
	for _, f := range ev.Failures {
		d.Failures = append(d.Failures, templateFailure[T]{text(f.Repo), text(f.Stage), text(f.Error)})
	}
	for k, v := range secrets {
		d.Secrets[k] = text(v)
	}
	return d
}

// maxWork is the most bytes the functions of one render may return, all calls together: a template can call them
// thousands of times, for each failure, and throw the results away.
const maxWork = 1 << 20

// budget is what one render has left of maxWork.
type budget struct{ left int }

// capped refuses a value longer than the largest payload, so that nested calls can't build a large one in memory,
// and any value once the render's budget is spent.
func (b *budget) capped(s string) (string, error) {
	if b.left -= len(s); b.left < 0 || len(s) > maxPayload {
		return "", errors.New("value too large")
	}
	return s, nil
}

// maxPrintArgs is the most values print, printf and println take, a piped one included and printf's format not:
// each can be as long as the stored event.
const maxPrintArgs = 8

// checkFormat refuses a width or precision: "%01000000d" would make a megabyte out of ten bytes.
func checkFormat(format string) error {
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		for i++; i < len(format) && strings.IndexByte("+-# ", format[i]) >= 0; i++ {
		}
		if i < len(format) && strings.IndexByte("0123456789*.[", format[i]) >= 0 {
			return errors.New("printf: no width, precision or argument index")
		}
	}
	return nil
}

func printArgs(a []any) error {
	if len(a) > maxPrintArgs {
		return fmt.Errorf("at most %d arguments", maxPrintArgs)
	}
	return nil
}

// funcs are the functions a template may call (see allowedFuncs); those that return a text cap it and take it
// from the budget.
func (b *budget) funcs() template.FuncMap {
	capped := b.capped
	return template.FuncMap{
		// json writes a value as JSON, so that a name with a quote can't break the payload
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			return capped(string(b))
		},
		"printf": func(format string, a ...any) (string, error) {
			if err := cmp.Or(checkFormat(format), printArgs(a)); err != nil {
				return "", err
			}
			return capped(fmt.Sprintf(format, a...))
		},
		"print": func(a ...any) (string, error) {
			if err := printArgs(a); err != nil {
				return "", err
			}
			return capped(fmt.Sprint(a...))
		},
		"println": func(a ...any) (string, error) {
			if err := printArgs(a); err != nil {
				return "", err
			}
			return capped(fmt.Sprintln(a...))
		},
	}
}

// templateFuncs are the functions a template is parsed with. They have no budget: a render binds its own.
var templateFuncs = new(budget).funcs()

// allowedFuncs are templateFuncs and the built-in functions that can't make a value longer. Not allowed: html, js
// and urlquery (each call can make its own result longer), slice and call.
var allowedFuncs = []string{"json", "printf", "print", "println", "and", "or", "not", "eq", "ne", "lt", "le", "gt", "ge", "len", "index"}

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
	if len(t.Templates()) > 1 {
		return nil, util.NewInvalidArgumentErrorf("payload template: define and block are not allowed")
	}
	if err := checkNodes(t.Root, false); err != nil {
		return nil, err
	}
	return t, nil
}

// checkNodes bounds the time and memory a template can take: no template calls, a range only over the event's
// failures (at most maxFailures), never nested, and what checkPipe refuses.
func checkNodes(n parse.Node, inRange bool) error {
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return nil
		}
		for _, c := range n.Nodes {
			if err := checkNodes(c, inRange); err != nil {
				return err
			}
		}
	case *parse.TemplateNode:
		return util.NewInvalidArgumentErrorf("payload template: template calls are not allowed")
	case *parse.ActionNode:
		return checkPipe(n.Pipe, false)
	case *parse.IfNode:
		return cmp.Or(checkPipe(n.Pipe, false), checkBranch(&n.BranchNode, inRange))
	case *parse.WithNode:
		return cmp.Or(checkPipe(n.Pipe, false), checkBranch(&n.BranchNode, inRange))
	case *parse.RangeNode:
		if inRange || !rangesFailures(n.Pipe) {
			return util.NewInvalidArgumentErrorf("payload template: range only over .Failures, and not nested")
		}
		return cmp.Or(checkPipe(n.Pipe, true), checkBranch(&n.BranchNode, true))
	}
	return nil
}

// checkPipe refuses what lets a template build a value in memory, however small the template: a variable (assigned
// to itself it doubles a text each time; only a range may declare its index and element), a function that isn't in
// allowedFuncs, a method that isn't in allowedMethods (checkFields), and a method call with arguments.
func checkPipe(p *parse.PipeNode, rangeDecl bool) error {
	if p == nil {
		return nil
	}
	if p.IsAssign || (len(p.Decl) > 0 && !rangeDecl) {
		return util.NewInvalidArgumentErrorf("payload template: variables are not allowed, except those of a range")
	}
	for i, c := range p.Cmds {
		fn, isFunc := c.Args[0].(*parse.IdentifierNode)
		if !isFunc && (i > 0 || len(c.Args) > 1) {
			return util.NewInvalidArgumentErrorf("payload template: methods with arguments are not allowed")
		}
		// what the print functions refuse when called is refused here where it can be seen
		if isFunc && strings.HasPrefix(fn.Ident, "print") {
			// counted as when called: with the value piped in, without printf's format
			values := len(c.Args) - 1 + min(i, 1)
			if fn.Ident == "printf" {
				values = max(values-1, 0)
			}
			if err := printArgs(make([]any, values)); err != nil {
				return util.NewInvalidArgumentErrorf("payload template: %s: %v", fn.Ident, err)
			}
			if format, ok := c.Args[min(1, len(c.Args)-1)].(*parse.StringNode); ok && fn.Ident == "printf" {
				if err := checkFormat(format.Text); err != nil {
					return util.NewInvalidArgumentErrorf("payload template: %v", err)
				}
			}
		}
		for _, a := range c.Args {
			if err := checkArg(a); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkArg(a parse.Node) error {
	switch a := a.(type) {
	case *parse.IdentifierNode:
		if !slices.Contains(allowedFuncs, a.Ident) {
			return util.NewInvalidArgumentErrorf("payload template: the function %s is not allowed", a.Ident)
		}
	case *parse.PipeNode:
		return checkPipe(a, false)
	case *parse.ChainNode:
		return cmp.Or(checkFields(a.Field), checkArg(a.Node))
	case *parse.FieldNode:
		return checkFields(a.Ident)
	case *parse.VariableNode:
		return checkFields(a.Ident[1:])
	}
	return nil
}

// allowedMethods are the methods a template may call: they return a number, so there is no text to count.
var allowedMethods = []string{"Unix"}

// dataMethods are the names of every method of every type a template can reach in its data.
// methodNames panics on a type whose methods can't be listed (an interface holds any type; a func or chan field
// has no place in the data), so that such a field is found when the package starts, not let through.
var dataMethods = methodNames(map[string]bool{}, map[reflect.Type]bool{}, reflect.TypeFor[templateData[string]](), reflect.TypeFor[templateData[jsonText]]())

func methodNames(names map[string]bool, seen map[reflect.Type]bool, types ...reflect.Type) map[string]bool {
	for _, t := range types {
		if seen[t] {
			continue
		}
		seen[t] = true
		for m := range t.Methods() {
			names[m.Name] = true
		}
		switch t.Kind() {
		case reflect.Interface, reflect.Func, reflect.Chan:
			panic("notify: template data of type " + t.String() + ": its methods can't be listed")
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			methodNames(names, seen, t.Elem())
		case reflect.Struct:
			for f := range t.Fields() {
				if f.IsExported() {
					methodNames(names, seen, f.Type)
				}
			}
		}
		if t.Kind() != reflect.Pointer {
			methodNames(names, seen, reflect.PointerTo(t))
		}
	}
	return names
}

// checkFields refuses a name that is a method of any type in the data, whatever value it is read from: what a
// method returns isn't counted (a text's MarshalJSON is a copy of it), so a template only reads fields.
func checkFields(idents []string) error {
	for _, id := range idents {
		if dataMethods[id] && !slices.Contains(allowedMethods, id) {
			return util.NewInvalidArgumentErrorf("payload template: the method %s is not allowed", id)
		}
	}
	return nil
}

func checkBranch(b *parse.BranchNode, inRange bool) error {
	if err := checkNodes(b.List, inRange); err != nil {
		return err
	}
	return checkNodes(b.ElseList, inRange)
}

// rangesFailures reports whether the pipeline is just .Failures or $.Failures.
func rangesFailures(p *parse.PipeNode) bool {
	if len(p.Cmds) != 1 || len(p.Cmds[0].Args) != 1 {
		return false
	}
	switch a := p.Cmds[0].Args[0].(type) {
	case *parse.FieldNode:
		return len(a.Ident) == 1 && a.Ident[0] == "Failures"
	case *parse.VariableNode:
		return len(a.Ident) == 2 && a.Ident[0] == "$" && a.Ident[1] == "Failures"
	}
	return false
}

// payload is the body sent for the event: the default JSON, or the template rendered with the secrets. For a JSON
// content type the template sees escaped texts and must render valid JSON.
func payload(tmpl, contentType string, ev *Event, secrets map[string]string) ([]byte, error) {
	if tmpl == "" {
		return json.Marshal(ev)
	}
	t, err := parseTemplate(tmpl)
	if err != nil {
		return nil, err
	}
	var data any = newTemplateData(ev, secrets, func(s string) string { return s })
	asJSON := isJSON(contentType)
	if asJSON {
		data = newTemplateData(ev, secrets, escape)
	}
	// this render's own budget, so that renders at the same time don't share one
	if t, err = t.Clone(); err != nil {
		return nil, err
	}
	t.Funcs((&budget{left: maxWork}).funcs())
	var buf bytes.Buffer
	if err := t.Execute(&limitedWriter{w: &buf, n: maxPayload}, data); err != nil {
		return nil, errTemplate
	}
	if asJSON && !json.Valid(buf.Bytes()) {
		return nil, errNotJSON
	}
	return buf.Bytes(), nil
}

// errNotJSON is a template that rendered no valid JSON for a JSON content type.
var errNotJSON = errors.New("the payload template does not render valid JSON")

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
// named secrets (and no other), with one failure and with as many and as long as a stored event holds, and, for a
// JSON content type, render valid JSON.
func ValidateTemplate(tmpl, contentType string, secretNames []string) error {
	if tmpl == "" {
		return nil
	}
	secrets := make(map[string]string, len(secretNames))
	for _, n := range secretNames {
		secrets[n] = `se"cret`
	}
	ev := sampleEvent(EventBackupFailed)
	ev.Failures = []Failure{{Repo: `org/re"po`, Stage: "upload", Error: `an "error"`}}
	_, err := payload(tmpl, contentType, ev, secrets)
	if err == nil {
		for len(ev.Failures) < maxFailures {
			ev.Failures = append(ev.Failures, Failure{Repo: strings.Repeat("r", 100) + `"`, Stage: "upload", Error: strings.Repeat("e", 370) + `"`})
		}
		_, err = payload(tmpl, contentType, ev, secrets)
	}
	switch {
	case errors.Is(err, errTemplate):
		return util.NewInvalidArgumentErrorf("the payload template fails on a sample event (unknown field or secret, or values of more than %d bytes in total?)", maxWork)
	case errors.Is(err, errNotJSON):
		return util.NewInvalidArgumentErrorf("the payload template does not render valid JSON")
	}
	return err
}

// CheckTemplate checks only the form of a payload template (cheap, no rendering).
func CheckTemplate(tmpl string) error {
	if tmpl == "" {
		return nil
	}
	_, err := parseTemplate(tmpl)
	return err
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
