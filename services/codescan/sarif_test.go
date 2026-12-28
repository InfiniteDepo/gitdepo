// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package codescan

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"maps"
	"os"
	"runtime"
	"strings"
	"testing"

	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func encode(t *testing.T, data []byte) string {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func parseFile(t *testing.T, name, checkout string) []*Run {
	data, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	decoded, err := DecodeSARIF(encode(t, data))
	require.NoError(t, err)
	assert.Equal(t, data, decoded)
	runs, err := ParseSARIF(decoded, checkout)
	require.NoError(t, err)
	return runs
}

func TestParseSemgrep(t *testing.T) {
	runs := parseFile(t, "semgrep.sarif", "file:///home/runner/work/app/app")
	require.Len(t, runs, 1)
	run := runs[0]
	assert.Equal(t, "Semgrep OSS", run.ToolName)
	assert.Equal(t, "1.90.0", run.ToolVersion)
	assert.Empty(t, run.Category)
	require.Len(t, run.Findings, 2)

	f := run.Findings[0]
	assert.Equal(t, "go.lang.security.audit.dangerous-exec-command.dangerous-exec-command", f.RuleID)
	assert.Equal(t, "error", f.Level, "from the rule's default configuration")
	assert.Empty(t, f.SecuritySeverity)
	assert.Equal(t, "cmd/run.go", f.Path)
	assert.Equal(t, []int{12, 12, 9, 40}, []int{f.StartLine, f.EndLine, f.StartColumn, f.EndColumn})
	assert.Equal(t, "Detected non-static command inside Command.\nAudit the input to 'exec.Command'.", f.Message, "newlines are kept")
	assert.Equal(t, "Semgrep Finding: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command", f.RuleDescription)
	assert.Len(t, f.Fingerprint, 64)

	g := run.Findings[1]
	assert.Equal(t, "note", g.Level)
	assert.Equal(t, "internal/check.go", g.Path, "an absolute URI below the checkout")
	assert.Equal(t, 30, g.EndLine, "no end line: the start line")
	assert.NotEqual(t, f.Fingerprint, g.Fingerprint)

	// without the checkout, an absolute URI is no repository path
	runs = parseFile(t, "semgrep.sarif", "")
	assert.Empty(t, runs[0].Findings[1].Path)
}

func TestParseTrivy(t *testing.T) {
	runs := parseFile(t, "trivy.sarif", "")
	require.Len(t, runs, 1)
	run := runs[0]
	assert.Equal(t, "Trivy", run.ToolName)
	assert.Equal(t, "0.56.2", run.ToolVersion)
	require.Len(t, run.Findings, 3)
	assert.Equal(t, "DS002", run.Findings[0].RuleID)
	assert.Equal(t, "high", run.Findings[0].SecuritySeverity, "security-severity as text")
	assert.Equal(t, "Image user should not be 'root'", run.Findings[0].RuleDescription)
	assert.Equal(t, "DS026", run.Findings[1].RuleID, "rule found by its index")
	assert.Equal(t, "low", run.Findings[1].SecuritySeverity)
	assert.Equal(t, "critical", run.Findings[2].SecuritySeverity, "security-severity as a number")
	assert.Equal(t, "go.mod", run.Findings[2].Path)
	// no fingerprints: rule and place decide, so the two Dockerfile results at the same place stay apart by rule
	assert.NotEqual(t, run.Findings[0].Fingerprint, run.Findings[1].Fingerprint)
	again := parseFile(t, "trivy.sarif", "")
	assert.Equal(t, run.Findings[0].Fingerprint, again[0].Findings[0].Fingerprint, "stable across uploads")
}

func TestParseSARIFCategories(t *testing.T) {
	log := `{"version":"2.1.0","runs":[
		{"tool":{"driver":{"name":"gosec"}},"automationDetails":{"id":"backend/run-17"},"results":[{"ruleId":"G204","message":{"text":"x"},"partialFingerprints":{"primaryLocationLineHash":"abc:1"}}]},
		{"tool":{"driver":{"name":"gosec"}},"automationDetails":{"id":"frontend"},"results":[]}]}`
	runs, err := ParseSARIF([]byte(log), "")
	require.NoError(t, err)
	require.Len(t, runs, 2)
	assert.Equal(t, "backend/", runs[0].Category, "the run ID after the last slash is not part of the category")
	assert.Equal(t, "frontend", runs[1].Category)
	assert.Equal(t, "warning", runs[0].Findings[0].Level, "the SARIF default")
	assert.Empty(t, runs[0].Findings[0].Path)

	// the partial fingerprint decides, not the place
	moved := strings.Replace(log, `"message":{"text":"x"}`, `"message":{"text":"x"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"a.go"},"region":{"startLine":9}}}]`, 1)
	runs2, err := ParseSARIF([]byte(moved), "")
	require.NoError(t, err)
	assert.Equal(t, runs[0].Findings[0].Fingerprint, runs2[0].Findings[0].Fingerprint)
}

func TestParseSARIFRefused(t *testing.T) {
	result := `{"ruleId":"r","message":{"text":"m"}}`
	for name, log := range map[string]string{
		"not JSON":           `{`,
		"version":            `{"version":"2.0.0","runs":[{"tool":{"driver":{"name":"t"}}}]}`,
		"no runs":            `{"version":"2.1.0","runs":[]}`,
		"too many runs":      `{"version":"2.1.0","runs":[` + strings.TrimSuffix(strings.Repeat(`{"tool":{"driver":{"name":"t"}}},`, MaxRuns+1), ",") + `]}`,
		"no tool name":       `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":" "}}}]}`,
		"same category":      `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"}}},{"tool":{"driver":{"name":"t"}}}]}`,
		"no rule":            `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"}},"results":[{"message":{"text":"m"}}]}]}`,
		"rule ID too long":   `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"}},"results":[{"ruleId":"` + strings.Repeat("r", 256) + `"}]}]}`,
		"too many results":   `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"}},"results":[` + strings.TrimSuffix(strings.Repeat(result+",", MaxResults+1), ",") + `]}]}`,
		"too many locations": `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"}},"results":[{"ruleId":"r","locations":[` + strings.TrimSuffix(strings.Repeat(`{},`, MaxLocations+1), ",") + `]}]}]}`,
		"fingerprints":       `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"}},"results":[{"ruleId":"r","partialFingerprints":{` + strings.TrimSuffix(strings.Repeat(`"k":"v",`, maxFingerprints+1), ",") + `}}]}]}`,
		"too many rules":     `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t","rules":[` + strings.TrimSuffix(strings.Repeat(`{"id":"r"},`, MaxRules+1), ",") + `]}}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSARIF([]byte(log), "")
			assert.ErrorIs(t, err, util.ErrInvalidArgument)
		})
	}
}

func TestDecodeSARIFLimits(t *testing.T) {
	_, err := DecodeSARIF("not base64!")
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = DecodeSARIF(base64.StdEncoding.EncodeToString([]byte("not gzip")))
	require.ErrorIs(t, err, util.ErrInvalidArgument)

	// a small file that inflates past the limit is refused without being read whole
	_, err = DecodeSARIF(strings.Repeat("A", base64.StdEncoding.EncodedLen(MaxCompressedBytes)+4))
	require.ErrorIs(t, err, util.ErrInvalidArgument, "too large before decoding")

	bomb := encode(t, make([]byte, MaxUncompressedBytes+1))
	assert.Less(t, len(bomb), 1<<20)
	_, err = DecodeSARIF(bomb)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	data, err := DecodeSARIF(encode(t, make([]byte, MaxUncompressedBytes)))
	require.NoError(t, err)
	assert.Len(t, data, MaxUncompressedBytes, "exactly the limit is accepted")
}

func TestRepoPath(t *testing.T) {
	for uri, want := range map[string]string{
		"src/a.go":                 "src/a.go",
		"./src/../b.go":            "b.go",
		"src%20dir/a.go":           "src dir/a.go",
		"../outside.go":            "",
		"/etc/passwd":              "",
		"https://example.com/a.go": "",
		"file:///work/app/x/y.go":  "x/y.go",
		"file:///work/apple/y.go":  "",
		"file:///other/y.go":       "",
		"a\x00b.go":                "ab.go",
	} {
		assert.Equal(t, want, repoPath(uri, "/work/app"), uri)
	}
}

func TestText(t *testing.T) {
	assert.Equal(t, "a\nb\tc", text("a\nb\tc\x1b", 100))
	assert.Equal(t, "a b", oneLine("a\nb", 100))
	cut := text(strings.Repeat("é", 100), 20)
	assert.LessOrEqual(t, len(cut), 20)
	assert.True(t, strings.HasSuffix(cut, "…"))
	assert.Equal(t, "\uFFFD", text("\xff", 10))
	assert.Equal(t, []string{"critical", "high", "medium", "low", "", ""}, []string{
		securitySeverity("9.0"), securitySeverity("7.0"), securitySeverity("4"), securitySeverity("0.1"), securitySeverity("0"), securitySeverity("true"),
	})
}

// Arrays of empty objects at the size limit (a few kB of gzip) are refused, or decoded, in bounded memory.
func TestParseSARIFBoundedMemory(t *testing.T) {
	fill := func(prefix, suffix string) []byte {
		n := (MaxUncompressedBytes - len(prefix) - len(suffix)) / 3
		return []byte(prefix + strings.TrimSuffix(strings.Repeat("{},", n), ",") + suffix)
	}
	head := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"}},"results":[`
	cases := map[string][]byte{
		"results":    fill(head, `]}]}`),
		"locations":  fill(head+`{"ruleId":"r","locations":[`, `]}]}]}`),
		"rules":      fill(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t","rules":[`, `]}}}]}`),
		"extensions": fill(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"},"extensions":[`, `]}}]}`),
		"runs":       fill(`{"version":"2.1.0","runs":[`, `]}`),
	}
	// the decoder matches field names without regard to case, so the counts must too
	for name, data := range maps.Clone(cases) {
		for _, variant := range []string{strings.ToUpper(name[:1]) + name[1:], strings.ToUpper(name)} {
			cases[variant] = bytes.Replace(data, []byte(`"`+name+`"`), []byte(`"`+variant+`"`), 1)
		}
	}
	fp := strings.TrimSuffix(strings.Repeat(`"k":"",`, (MaxUncompressedBytes-200)/7), ",")
	for _, key := range []string{"partialFingerprints", "PartialFingerprints", "FINGERPRINTS"} {
		cases[key] = []byte(head + `{"ruleId":"r","` + key + `":{` + fp + `}}]}]}`)
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			_, err := ParseSARIF(data, "")
			runtime.ReadMemStats(&after)
			require.ErrorIs(t, err, util.ErrInvalidArgument)
			assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<20), "allocated bytes")
		})
	}
}

func TestParseCodeQL(t *testing.T) {
	runs := parseFile(t, "codeql.sarif", "")
	require.Len(t, runs, 1)
	assert.Equal(t, "CodeQL", runs[0].ToolName)
	require.Len(t, runs[0].Findings, 1)
	f := runs[0].Findings[0]
	// the rule is in an extension, named by rule.toolComponent
	assert.Equal(t, "go/sql-injection", f.RuleID)
	assert.Equal(t, "Database query built from user-controlled sources", f.RuleDescription)
	assert.Equal(t, "error", f.Level)
	assert.Equal(t, "high", f.SecuritySeverity)
	assert.Equal(t, "internal/store/query.go", f.Path)
	assert.Equal(t, 42, f.StartLine)
}

// A security-severity that is no number is no severity, and costs no more memory than its bytes.
func TestParseSecuritySeverity(t *testing.T) {
	rule := func(sev string) string {
		return `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t","rules":[{"id":"r","properties":{"security-severity":` + sev + `}}]}},"results":[{"ruleId":"r"}]}]}`
	}
	for sev, want := range map[string]string{`"9.1"`: "critical", `" 7.0 "`: "high", `4`: "medium", `0.5`: "low", `"NaN"`: "", `"high"`: "", `{}`: "", `null`: "", `11`: ""} {
		runs, err := ParseSARIF([]byte(rule(sev)), "")
		require.NoError(t, err, sev)
		assert.Equal(t, want, runs[0].Findings[0].SecuritySeverity, sev)
	}
	big := rule("[" + strings.TrimSuffix(strings.Repeat("0,", (MaxUncompressedBytes-200)/2), ",") + "]")
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	runs, err := ParseSARIF([]byte(big), "")
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	assert.Empty(t, runs[0].Findings[0].SecuritySeverity)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(96<<20), "allocated bytes")
}

// Only the exact keys of the format are decoded (hardening): a member under any other name is skipped like every
// unknown member, whatever it holds, and costs no memory.
func TestParseSARIFExactKeys(t *testing.T) {
	// keys that a decoder matching member names by a hash takes for the named ones
	const likeRuns, likeExtensions = `\u0744\u0109\u03f2\u0398\u0100\u07df\u1e70`, `\u03f9\u014f\u00b0\u0605\u03af\u00cb\u052d`
	fill := func(prefix, suffix string) []byte {
		n := (MaxUncompressedBytes - len(prefix) - len(suffix)) / 3
		return []byte(prefix + strings.TrimSuffix(strings.Repeat("{},", n), ",") + suffix)
	}
	run := `{"tool":{"driver":{"name":"t"}},"results":[{"ruleId":"r"}]}`
	for name, data := range map[string][]byte{
		"runs":       fill(`{"version":"2.1.0","runs":[`+run+`],"`+likeRuns+`":[`, `]}`),
		"extensions": fill(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"t"},"`+likeExtensions+`":[`, `]},"results":[{"ruleId":"r"}]}]}`),
		"more runs":  []byte(`{"version":"2.1.0","runs":[` + run + `],"` + likeRuns + `":[` + strings.TrimSuffix(strings.Repeat(`{"tool":{"driver":{"name":"u"}}},`, 2), ",") + `]}`),
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			runs, err := ParseSARIF(data, "")
			runtime.ReadMemStats(&after)
			require.NoError(t, err)
			require.Len(t, runs, 1)
			assert.Equal(t, "t", runs[0].ToolName)
			assert.Len(t, runs[0].Findings, 1)
			assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<20), "allocated bytes")
		})
	}
}

// A rule.toolComponent that names its component (by name or guid, without an index) means that component: its
// rules are never looked up in the driver.
func TestParseToolComponentByName(t *testing.T) {
	log := func(rule string) string {
		return `{"version":"2.1.0","runs":[{"tool":{
			"driver":{"name":"t","rules":[{"id":"shared","name":"driver rule"},{"id":"only-driver","name":"driver rule"}]},
			"extensions":[{"name":"ext","guid":"11111111-1111-4111-8111-111111111111","rules":[{"id":"ext-rule","name":"extension rule"},{"id":"shared","name":"extension rule"}]}]},
			"results":[{"rule":` + rule + `}]}]}`
	}
	const guid = `"guid":"11111111-1111-4111-8111-111111111111"`
	for rule, want := range map[string][2]string{
		`{"index":0,"toolComponent":{"name":"ext"}}`:                                      {"ext-rule", "extension rule"},
		`{"index":0,"toolComponent":{` + guid + `}}`:                                      {"ext-rule", "extension rule"},
		`{"index":0,"toolComponent":{"name":"other",` + guid + `}}`:                       {"ext-rule", "extension rule"}, // the guid decides
		`{"id":"shared","toolComponent":{"name":"ext"}}`:                                  {"shared", "extension rule"},
		`{"id":"only-driver","toolComponent":{"name":"ext"}}`:                             {"only-driver", ""},
		`{"id":"shared","index":0,"toolComponent":{"name":"missing"}}`:                    {"shared", ""},
		`{"id":"shared","toolComponent":{"guid":"22222222-2222-4222-8222-222222222222"}}`: {"shared", ""},
		`{"id":"shared","toolComponent":{"name":"t"}}`:                                    {"shared", "driver rule"}, // the driver, by its name
		`{"id":"shared","toolComponent":{}}`:                                              {"shared", "driver rule"}, // no component named: the driver
		`{"index":1,"toolComponent":{"index":0}}`:                                         {"shared", "extension rule"},
	} {
		runs, err := ParseSARIF([]byte(log(rule)), "")
		require.NoError(t, err, rule)
		f := runs[0].Findings[0]
		assert.Equal(t, want, [2]string{f.RuleID, f.RuleName}, rule)
	}
	// a rule known only by its index in a component that is not there is no rule
	_, err := ParseSARIF([]byte(log(`{"index":0,"toolComponent":{"name":"missing"}}`)), "")
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}
