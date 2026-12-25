// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"fmt"
	"reflect"
	"runtime"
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

// doublingTemplate builds a megabyte and doubles it nine times: 293 bytes of template for half a gigabyte.
func doublingTemplate() string {
	return `{{$x := printf "%01000000d" 1}}` + strings.Repeat(`{{$x = printf "%s%s" $x $x}}`, 9) + `{{len $x}}`
}

// allocated is the memory f allocates, in bytes.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A template can't build a large value in memory: no variables, no padding, no method calls with arguments, only
// the listed functions, and every function's result is capped.
func TestTemplateGrowth(t *testing.T) {
	ev := failedEvent()
	ev.normalize()
	grow := []string{
		doublingTemplate(),
		`{{$x := .Policy.Name}}{{$x}}`,
		`{{with $x := .Policy.Name}}{{$x}}{{end}}`,
		`{{if $x := .Policy.Name}}{{$x}}{{end}}`,
		`{{range $f := .Failures}}{{$f = $f}}{{end}}`,
		`{{len (printf "%01000000d" 1)}}`,
		`{{len (printf "%1000000s" "")}}`,
		`{{len (printf "%.1000000f" 1.0)}}`,
		`{{len (printf "%*d" 1000000 1)}}`,
		`{{len (printf "%[1]*d" 1000000)}}`,
		// a layout's digits are layout again: each call can double the text
		`{{.Run.StartedAt.Format (.Run.StartedAt.Format "2006")}}`,
		`{{"2006" | .Run.StartedAt.Format}}`,
		`{{(.Run.StartedAt).Format "2006"}}`,
		`{{js .Policy.Name}}`,
		`{{html .Policy.Name}}`,
		`{{urlquery .Policy.Name}}`,
		`{{call .Policy.Name}}`,
		`{{slice .Policy.Name 1}}`,
		`{{len (print . . . . . . . . .)}}`,
	}
	for _, tmpl := range grow {
		var checkErr, validateErr, sendErr error
		got := allocated(func() {
			checkErr = CheckTemplate(tmpl)
			validateErr = ValidateTemplate(tmpl, "text/plain", nil)
			_, sendErr = payload(tmpl, "text/plain", &ev, nil)
		})
		require.ErrorIs(t, checkErr, util.ErrInvalidArgument, tmpl)
		require.ErrorIs(t, validateErr, util.ErrInvalidArgument, tmpl)
		require.Error(t, sendErr, tmpl)
		assert.Less(t, got, uint64(1<<20), tmpl)
	}

	// what passes the check is stopped when a value passes the payload limit: json doubles the backslashes of its
	// own result, hex doubles a text
	nested := `"` + strings.Repeat(`\`, 512) + `"`
	for range 16 {
		nested = `(json ` + nested + `)`
	}
	hex := `"0123456789abcdef"`
	for range 20 {
		hex = `(printf "%x" ` + hex + `)`
	}
	for _, tmpl := range []string{`{{len ` + nested + `}}`, `{{len ` + hex + `}}`} {
		require.NoError(t, CheckTemplate(tmpl))
		var err error
		got := allocated(func() { _, err = payload(tmpl, "text/plain", &ev, nil) })
		require.ErrorIs(t, err, errTemplate)
		assert.Less(t, got, uint64(32*maxPayload), tmpl) // the values on the way up, and their buffers
		require.ErrorIs(t, ValidateTemplate(tmpl, "text/plain", nil), util.ErrInvalidArgument)
	}

	// what stays allowed
	for tmpl, want := range map[string]string{
		`{{printf "%d of %d repos, %s" .Summary.ReposFailed .Summary.ReposTotal .Run.Status}}`:       "2 of 42 repos, failed",
		`{{print .Summary.ReposFailed "/" .Summary.ReposTotal}}`:                                     "2/42",
		`{{printf "100%% %v" .Policy.ID}}`:                                                           "100% 3",
		`{{if and (gt .Summary.ReposFailed 1) (not (eq .Run.Status "ok"))}}{{len .Failures}}{{end}}`: "1",
		`{{(index .Failures 0).Stage}} {{.Run.StartedAt.Unix}}`:                                      "upload 1791079200",
		`{{range $i, $f := .Failures}}{{if $i}},{{end}}{{$f.Repo | json}}{{end}}`:                    `"payments/ledger"`,
	} {
		require.NoError(t, ValidateTemplate(tmpl, "text/plain", nil), tmpl)
		b, err := payload(tmpl, "text/plain", &ev, nil)
		require.NoError(t, err, tmpl)
		assert.Equal(t, want, string(b), tmpl)
	}
}

// fullEvent is an event with the most failures, about as large as a stored event gets.
func fullEvent(t *testing.T) *Event {
	ev := failedEvent()
	ev.Failures = nil
	for range maxFailures {
		ev.Failures = append(ev.Failures, Failure{Repo: strings.Repeat("r", 100), Stage: "upload", Error: strings.Repeat("e", 370) + `"`})
	}
	data, err := ev.encode()
	require.NoError(t, err)
	require.Len(t, ev.Failures, maxFailures)
	require.Greater(t, len(data), maxData*3/4)
	return &ev
}

// One render has one budget for everything its functions return, so a template that builds many values just under
// the limit of one, for each failure, stops early; the save checks it with a full list of failures.
func TestTemplateWorkBudget(t *testing.T) {
	ev := fullEvent(t)
	fill := func(action string) string {
		return `{{range .Failures}}` + strings.Repeat(action, (maxTemplate-32)/len(action)) + `{{end}}`
	}
	probes := []string{
		// cheap with one failure, far too much with a hundred
		`{{range .Failures}}{{if len (printf "%q%q" $.Failures $.Failures)}}{{end}}{{end}}`,
		fill(`{{if len (printf "%q%q" $.Failures $.Failures)}}{{end}}`),
		fill(`{{if len (print $.Failures $.Failures $.Failures)}}{{end}}`),
		fill(`{{if len (println $.Failures $.Failures $.Failures)}}{{end}}`),
		fill(`{{if len (json $.Failures)}}{{end}}`),
		fill(`{{if len (printf "%x" (printf "%x" (json $.Failures)))}}{{end}}`),
	}
	for _, tmpl := range probes {
		for _, ct := range []string{"text/plain", "application/json"} {
			require.NoError(t, CheckTemplate(tmpl))
			var sendErr, saveErr error
			start := time.Now()
			got := allocated(func() {
				saveErr = ValidateTemplate(tmpl, ct, nil)
				_, sendErr = payload(tmpl, ct, ev, nil)
			})
			require.ErrorIs(t, saveErr, util.ErrInvalidArgument, tmpl[:80])
			require.ErrorIs(t, sendErr, errTemplate, tmpl[:80])
			assert.Less(t, got, uint64(32<<20), tmpl[:80]) // two renders: the budget each, the last value and its buffers
			assert.Less(t, time.Since(start), 2*time.Second, tmpl[:80])
		}
	}

	// a method is no function: its result would not be counted, so a template can only read fields. With a JSON
	// content type every text has MarshalJSON, and texts that grow when escaped make each call costly.
	grown := *ev
	grown.Run.URL = "https://git.example.com/" + strings.Repeat("<", 2000)
	grown.Policy.Name = strings.Repeat("<", maxText)
	grown.Failures = nil
	for range maxFailures {
		grown.Failures = append(grown.Failures, Failure{Repo: strings.Repeat("<", 100), Stage: "upload", Error: strings.Repeat("<", 370)})
	}
	for _, tmpl := range []string{
		fill(`{{if len $.Run.URL.MarshalJSON}}{{end}}`),
		fill(`{{if len $.Policy.Name.MarshalJSON}}{{end}}`),
		fill(`{{if len (index $.Failures 0).Error.MarshalJSON}}{{end}}`),
		fill(`{{if len .Error.MarshalJSON}}{{end}}`),
		fill(`{{with .Error}}{{if len .MarshalJSON}}{{end}}{{end}}`),
		`{{range $i, $f := .Failures}}{{if len $f.Error.MarshalJSON}}{{end}}{{end}}`,
		`{{if len ($.Run.URL).MarshalJSON}}{{end}}`,
		`{{if len (.Run.URL | json).MarshalJSON}}{{end}}`,
		fill(`{{if len $.Run.StartedAt.String}}{{end}}`),
		`{{.Run.StartedAt.UTC.Unix}}`,
		`{{.Run.StartedAt.GoString}}`,
		`{{.Run.FinishedAt.MarshalText}}`,
	} {
		for _, ct := range []string{"text/plain", "application/json"} {
			var checkErr, saveErr, sendErr error
			got := allocated(func() {
				checkErr = CheckTemplate(tmpl)
				saveErr = ValidateTemplate(tmpl, ct, nil)
				_, sendErr = payload(tmpl, ct, &grown, nil)
			})
			require.ErrorIs(t, checkErr, util.ErrInvalidArgument, tmpl[:min(len(tmpl), 60)])
			require.ErrorIs(t, saveErr, util.ErrInvalidArgument, tmpl[:min(len(tmpl), 60)])
			require.ErrorIs(t, sendErr, util.ErrInvalidArgument, tmpl[:min(len(tmpl), 60)])
			assert.Less(t, got, uint64(4<<20), tmpl[:min(len(tmpl), 60)]) // three parses of a template of full length, nothing rendered
		}
	}
	// no field of the event has the name of a method, and a secret of such a name is read with index
	for tmpl, ct := range map[string]string{
		`{{.Event}} {{.Instance}} {{.Policy.ID}} {{.Policy.Name}} {{.Run.ID}} {{.Run.Status}} {{.Run.StartedAt}} {{.Run.FinishedAt}} {{.Run.URL}}`: "text/plain",
		`{{.Summary.ReposTotal}}{{range .Failures}}{{.Repo}} {{.Stage}} {{.Error}}{{end}} {{index .Secrets "String"}} {{.Run.StartedAt.Unix}}`:     "text/plain",
		`{"a":"{{.Run.URL}}","b":{{json .Policy.Name}},"c":{{json .}},"d":"{{index .Secrets "String"}}","e":{{.Run.FinishedAt.Unix}}}`:             "application/json",
	} {
		require.NoError(t, ValidateTemplate(tmpl, ct, []string{"String"}), tmpl)
	}
	require.ErrorIs(t, CheckTemplate(`{{.Secrets.String}}`), util.ErrInvalidArgument)

	// a payload that lists every failure stays far below the budget
	for tmpl, ct := range map[string]string{
		`{{range .Failures}}{{json .}}{{printf "%s: %s\n" .Repo .Error}}{{end}}`:               "text/plain",
		`[{{range $i, $f := .Failures}}{{if $i}},{{end}}{{json $f}}{{end}}]`:                   "application/json",
		`{"text":"{{range .Failures}}{{print .Repo " " .Stage}} {{.Error}}; {{end}}","n":100}`: "application/json",
	} {
		require.NoError(t, ValidateTemplate(tmpl, ct, nil), tmpl)
		_, err := payload(tmpl, ct, ev, nil)
		require.NoError(t, err, tmpl)
	}

	// each render has its own budget: renders at the same time, each using most of one, all pass
	most := `{{range .Failures}}{{if len (printf "%s" .Error)}}{{end}}{{end}}` + strings.Repeat(`{{if len (json $.Failures)}}{{end}}`, 12)
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() {
			_, err := payload(most, "text/plain", ev, nil)
			errs <- err
		}()
	}
	for range cap(errs) {
		require.NoError(t, <-errs)
	}
	// and a few more values are too many
	_, err := payload(most+strings.Repeat(`{{if len (json $.Failures)}}{{end}}`, 12), "text/plain", ev, nil)
	require.ErrorIs(t, err, errTemplate)
}

// print, printf and println take at most maxPrintArgs values (printf's format is not one of them), counted the
// same way when the template is saved and when it is rendered; a piped value is one of them.
func TestPrintArgLimit(t *testing.T) {
	ev := failedEvent()
	ev.normalize()
	args := func(n int) string { return strings.Repeat(" 1", n) }
	verbs := func(n int) string { return strings.Repeat("%d", n) }
	for tmpl, want := range map[string]string{
		`{{printf "` + verbs(maxPrintArgs) + `"` + args(maxPrintArgs) + `}}`:       strings.Repeat("1", maxPrintArgs),
		`{{print` + args(maxPrintArgs) + `}}`:                                      strings.TrimSpace(args(maxPrintArgs)),
		`{{println` + args(maxPrintArgs) + `}}`:                                    strings.TrimSpace(args(maxPrintArgs)) + "\n",
		`{{1 | printf "` + verbs(maxPrintArgs) + `"` + args(maxPrintArgs-1) + `}}`: strings.Repeat("1", maxPrintArgs),
		`{{1 | print` + args(maxPrintArgs-1) + `}}`:                                strings.TrimSpace(args(maxPrintArgs)),
		`{{"x" | printf}}`: "x",
	} {
		require.NoError(t, CheckTemplate(tmpl), tmpl)
		require.NoError(t, ValidateTemplate(tmpl, "text/plain", nil), tmpl)
		b, err := payload(tmpl, "text/plain", &ev, nil)
		require.NoError(t, err, tmpl)
		assert.Equal(t, want, string(b), tmpl)
	}
	for _, tmpl := range []string{
		`{{printf "` + verbs(maxPrintArgs+1) + `"` + args(maxPrintArgs+1) + `}}`,
		`{{print` + args(maxPrintArgs+1) + `}}`,
		`{{println` + args(maxPrintArgs+1) + `}}`,
		`{{1 | printf "` + verbs(maxPrintArgs+1) + `"` + args(maxPrintArgs) + `}}`,
		`{{1 | print` + args(maxPrintArgs) + `}}`,
		`{{if len (1 | println` + args(maxPrintArgs) + `)}}{{end}}`,
	} {
		require.ErrorIs(t, CheckTemplate(tmpl), util.ErrInvalidArgument, tmpl)
		require.ErrorIs(t, ValidateTemplate(tmpl, "text/plain", nil), util.ErrInvalidArgument, tmpl)
		// the render refuses it as well, were it stored before the check
		_, err := payload(tmpl, "text/plain", &ev, nil)
		require.Error(t, err, tmpl)
	}
}

// A field means the same in every content type: .Event is the event's name, never the whole event, and the whole
// data as JSON is the default payload (no secrets).
func TestTemplateFields(t *testing.T) {
	defer test.MockVariableValue(&setting.AppURL, "https://git.example.com/")()
	ev := failedEvent()
	ev.normalize()
	secrets := map[string]string{"key": "s3cret-value"}
	want := []string{"backup.failed", "https://git.example.com", `nightly-"platform"`, "failed"}

	b, err := payload("{{.Event}}\n{{.Instance}}\n{{.Policy.Name}}\n{{.Run.Status}}", "text/plain", &ev, secrets)
	require.NoError(t, err)
	assert.Equal(t, strings.Join(want, "\n"), string(b))

	b, err = payload(`["{{.Event}}","{{.Instance}}","{{.Policy.Name}}","{{.Run.Status}}"]`, "application/json", &ev, secrets)
	require.NoError(t, err)
	assert.Equal(t, `["backup.failed","https://git.example.com","nightly-\"platform\"","failed"]`, string(b))

	def, err := payload("", "", &ev, nil)
	require.NoError(t, err)
	for _, contentType := range []string{"text/plain", "application/json"} {
		b, err = payload(`{{json .}}`, contentType, &ev, secrets)
		require.NoError(t, err, contentType)
		assert.JSONEq(t, string(def), string(b), contentType)
		assert.NotContains(t, string(b), "s3cret", contentType)
	}
}

// A data type whose methods can't be listed (an interface holds any type) is refused when the package starts,
// instead of letting its methods through the field check.
func TestMethodNamesFailsClosed(t *testing.T) {
	for _, typ := range []any{
		struct{ V any }{},
		struct{ F func() string }{},
		struct{ C chan string }{},
		struct{ M map[string]fmt.Stringer }{},
		struct{ S []*any }{},
	} {
		assert.Panics(t, func() { methodNames(map[string]bool{}, map[reflect.Type]bool{}, reflect.TypeOf(typ)) }, "%T", typ)
	}
	assert.NotPanics(t, func() {
		methodNames(map[string]bool{}, map[reflect.Type]bool{}, reflect.TypeOf(struct {
			T *time.Time
			M map[string][]jsonText
			u any
		}{}))
	})
}
