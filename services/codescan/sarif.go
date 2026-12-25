// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package codescan

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	codescan_model "forgejo.org/models/codescan"
	"forgejo.org/modules/json"
	"forgejo.org/modules/util"
)

// The limits of an upload. A larger upload is refused whole (never cut short: a result left out would fix its alert).
const (
	MaxCompressedBytes   = 10 << 20 // the gzip file, as GitHub
	MaxUncompressedBytes = 32 << 20
	MaxRuns              = 20
	MaxResults           = 25000 // over all runs
	MaxRules             = 25000 // per run, over the driver and its extensions

	maxToolName    = 128
	maxRuleID      = 255
	maxRuleName    = 255
	maxCategory    = 255
	maxDescription = 1024
	maxMessage     = 4096
	maxPath        = 4096
)

// Run is one tool's results of an upload.
type Run struct {
	ToolName, ToolVersion, Category string
	Findings                        []*codescan_model.Finding
}

type sarifText struct {
	Text string `json:"text"`
}

type sarifRule struct {
	ID                   string     `json:"id"`
	Name                 string     `json:"name"`
	ShortDescription     *sarifText `json:"shortDescription"`
	FullDescription      *sarifText `json:"fullDescription"`
	DefaultConfiguration *struct {
		Level string `json:"level"`
	} `json:"defaultConfiguration"`
	Properties struct {
		SecuritySeverity any `json:"security-severity"`
	} `json:"properties"`
}

type sarifComponent struct {
	Name            string      `json:"name"`
	Version         string      `json:"version"`
	SemanticVersion string      `json:"semanticVersion"`
	Rules           []sarifRule `json:"rules"`
}

type sarifResult struct {
	RuleID    string `json:"ruleId"`
	RuleIndex *int   `json:"ruleIndex"`
	Rule      *struct {
		ID    string `json:"id"`
		Index *int   `json:"index"`
	} `json:"rule"`
	Level     string    `json:"level"`
	Message   sarifText `json:"message"`
	Locations []struct {
		PhysicalLocation struct {
			ArtifactLocation struct {
				URI string `json:"uri"`
			} `json:"artifactLocation"`
			Region struct {
				StartLine   int `json:"startLine"`
				EndLine     int `json:"endLine"`
				StartColumn int `json:"startColumn"`
				EndColumn   int `json:"endColumn"`
			} `json:"region"`
		} `json:"physicalLocation"`
	} `json:"locations"`
	PartialFingerprints map[string]string `json:"partialFingerprints"`
	Fingerprints        map[string]string `json:"fingerprints"`
}

type sarifLog struct {
	Version string `json:"version"`
	Runs    []struct {
		Tool struct {
			Driver     sarifComponent   `json:"driver"`
			Extensions []sarifComponent `json:"extensions"`
		} `json:"tool"`
		AutomationDetails *struct {
			ID string `json:"id"`
		} `json:"automationDetails"`
		Results []sarifResult `json:"results"`
	} `json:"runs"`
}

func invalid(format string, args ...any) error {
	return util.NewInvalidArgumentErrorf("SARIF: "+format, args...)
}

// DecodeSARIF decodes the sarif field of an upload: a gzip file in base64 (as GitHub's API), at most
// MaxCompressedBytes, that inflates to at most MaxUncompressedBytes.
func DecodeSARIF(encoded string) ([]byte, error) {
	if len(encoded) > base64.StdEncoding.EncodedLen(MaxCompressedBytes) {
		return nil, invalid("the file is larger than %d bytes", MaxCompressedBytes)
	}
	compressed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, invalid("not base64")
	}
	zr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, invalid("not gzip")
	}
	data, err := io.ReadAll(io.LimitReader(zr, MaxUncompressedBytes+1))
	if err != nil {
		return nil, invalid("not gzip")
	}
	if len(data) > MaxUncompressedBytes {
		return nil, invalid("the file inflates to more than %d bytes", MaxUncompressedBytes)
	}
	return data, nil
}

// ParseSARIF reads a SARIF 2.1.0 log into one Run per tool run. checkoutURI, if set, is the directory the tool ran in:
// absolute file URIs below it become repository paths.
func ParseSARIF(data []byte, checkoutURI string) ([]*Run, error) {
	var log sarifLog
	if err := json.Unmarshal(data, &log); err != nil {
		return nil, invalid("not valid JSON")
	}
	if log.Version != "2.1.0" {
		return nil, invalid("only version 2.1.0 is supported")
	}
	if len(log.Runs) == 0 || len(log.Runs) > MaxRuns {
		return nil, invalid("an upload holds 1 to %d runs", MaxRuns)
	}
	results := 0
	for _, r := range log.Runs {
		results += len(r.Results)
	}
	if results > MaxResults {
		return nil, invalid("more than %d results", MaxResults)
	}
	base := strings.TrimSuffix(strings.TrimPrefix(checkoutURI, "file://"), "/")

	runs := make([]*Run, 0, len(log.Runs))
	seen := map[[2]string]bool{}
	for i := range log.Runs {
		r := &log.Runs[i]
		driver := &r.Tool.Driver
		run := &Run{ToolName: oneLine(driver.Name, maxToolName), ToolVersion: oneLine(cmp.Or(driver.SemanticVersion, driver.Version), maxToolName)}
		if run.ToolName == "" {
			return nil, invalid("run %d has no tool name", i)
		}
		if r.AutomationDetails != nil {
			id := r.AutomationDetails.ID
			if j := strings.LastIndexByte(id, '/'); j >= 0 {
				id = id[:j+1] // "category/run-id": the run ID is not part of the category
			}
			run.Category = oneLine(id, maxCategory)
		}
		k := [2]string{run.ToolName, run.Category}
		if seen[k] {
			return nil, invalid("two runs of tool %q with the same category", run.ToolName)
		}
		seen[k] = true

		comps := append([]sarifComponent{*driver}, r.Tool.Extensions...)
		nRules := 0
		for _, c := range comps {
			nRules += len(c.Rules)
		}
		if nRules > MaxRules {
			return nil, invalid("run %d has more than %d rules", i, MaxRules)
		}
		rules := make(map[string]*sarifRule, nRules)
		for _, c := range comps {
			for j := range c.Rules {
				if _, ok := rules[c.Rules[j].ID]; !ok {
					rules[c.Rules[j].ID] = &c.Rules[j]
				}
			}
		}
		for j := range r.Results {
			f, err := finding(&r.Results[j], driver.Rules, rules, base)
			if err != nil {
				return nil, invalid("run %d result %d: %v", i, j, err)
			}
			run.Findings = append(run.Findings, f)
		}
		runs = append(runs, run)
	}
	return runs, nil
}

func finding(res *sarifResult, driverRules []sarifRule, rules map[string]*sarifRule, base string) (*codescan_model.Finding, error) {
	id := res.RuleID
	if id == "" && res.Rule != nil {
		id = res.Rule.ID
	}
	idx := res.RuleIndex
	if idx == nil && res.Rule != nil {
		idx = res.Rule.Index
	}
	var rule *sarifRule
	if id == "" && idx != nil && *idx >= 0 && *idx < len(driverRules) {
		rule = &driverRules[*idx]
		id = rule.ID
	} else if id != "" {
		rule = rules[id]
	}
	if id == "" || !utf8.ValidString(id) || len(id) > maxRuleID || strings.ContainsFunc(id, unicode.IsControl) {
		return nil, invalid("a result needs a rule ID of at most %d bytes", maxRuleID)
	}
	f := &codescan_model.Finding{RuleID: id, Level: res.Level, Message: text(res.Message.Text, maxMessage)}
	if rule != nil {
		f.RuleName = oneLine(rule.Name, maxRuleName)
		if d := rule.ShortDescription; d != nil && d.Text != "" {
			f.RuleDescription = text(d.Text, maxDescription)
		} else if d := rule.FullDescription; d != nil {
			f.RuleDescription = text(d.Text, maxDescription)
		}
		if f.Level == "" && rule.DefaultConfiguration != nil {
			f.Level = rule.DefaultConfiguration.Level
		}
		f.SecuritySeverity = securitySeverity(rule.Properties.SecuritySeverity)
	}
	if !slices.Contains(codescan_model.Levels, f.Level) {
		f.Level = "warning" // the SARIF default
	}
	if len(res.Locations) > 0 {
		loc := &res.Locations[0].PhysicalLocation
		f.Path = repoPath(loc.ArtifactLocation.URI, base)
		reg := &loc.Region
		f.StartLine, f.EndLine, f.StartColumn, f.EndColumn = max(reg.StartLine, 0), max(reg.EndLine, 0), max(reg.StartColumn, 0), max(reg.EndColumn, 0)
		if f.EndLine < f.StartLine {
			f.EndLine = f.StartLine
		}
	}
	f.Fingerprint = fingerprint(res, f)
	return f, nil
}

// fingerprint identifies a finding across uploads: the tool's partialFingerprints, else its fingerprints, else a
// hash of the rule and the place.
func fingerprint(res *sarifResult, f *codescan_model.Finding) string {
	h := sha256.New()
	for _, m := range []map[string]string{res.PartialFingerprints, res.Fingerprints} {
		if len(m) == 0 {
			continue
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			_, _ = io.WriteString(h, k+"\x00"+m[k]+"\x00")
		}
		return hex.EncodeToString(h.Sum(nil))
	}
	_, _ = io.WriteString(h, "place\x00"+f.RuleID+"\x00"+f.Path+"\x00"+strconv.Itoa(f.StartLine)+"\x00"+strconv.Itoa(f.StartColumn))
	return hex.EncodeToString(h.Sum(nil))
}

// securitySeverity maps a rule's security-severity (a CVSS-like score, as text or number) to GitHub's levels.
func securitySeverity(raw any) string {
	var score float64
	var err error
	switch v := raw.(type) {
	case string:
		score, err = strconv.ParseFloat(strings.TrimSpace(v), 64)
	case float64:
		score = v
	default:
		return ""
	}
	switch {
	case err != nil || score <= 0 || score > 10:
		return ""
	case score >= 9:
		return "critical"
	case score >= 7:
		return "high"
	case score >= 4:
		return "medium"
	default:
		return "low"
	}
}

// repoPath turns an artifact URI into a path in the repository: relative URIs as they are, absolute file URIs below
// the checkout; anything else (outside the checkout, another scheme) is no path.
func repoPath(uri, base string) string {
	if u, err := url.PathUnescape(uri); err == nil {
		uri = u
	}
	if rest, ok := strings.CutPrefix(uri, "file://"); ok {
		if base == "" || !strings.HasPrefix(rest, base+"/") {
			return ""
		}
		uri = rest[len(base)+1:]
	} else if strings.Contains(uri, "://") || strings.HasPrefix(uri, "/") {
		return ""
	}
	p := path.Clean(uri)
	if p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return ""
	}
	return oneLine(p, maxPath)
}

// text is upload text as stored: valid UTF-8, no control characters but newlines and tabs, at most limit bytes.
func text(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, strings.ToValidUTF8(s, "\uFFFD"))
	s, _ = util.SplitStringAtByteN(strings.TrimSpace(s), limit) // a cut text ends in "…"
	return s
}

// oneLine is text without newlines and tabs.
func oneLine(s string, limit int) string {
	return text(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, s), limit)
}
