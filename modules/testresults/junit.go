// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package testresults reads test result files (JUnit XML) into a flat list of test cases.
package testresults

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Status is the outcome of one test case. The values are stored, and sorting by them puts failures first.
type Status int

const (
	StatusFailed  Status = 1 // an assertion failed (<failure>)
	StatusError   Status = 2 // the test could not run or crashed (<error>)
	StatusSkipped Status = 3
	StatusPassed  Status = 4
)

// IsFailure tells whether the status counts as a failed test.
func (s Status) IsFailure() bool {
	return s == StatusFailed || s == StatusError
}

// Limits bound what one file may cost to read.
type Limits struct {
	MaxCases      int           // test cases in one file
	MaxDepth      int           // element nesting
	MaxNameBytes  int           // suite and test names are cut to this many bytes
	MaxMessage    int           // failure messages are cut to this many bytes
	MaxDetails    int           // stack traces are cut to this many bytes
	ParseDeadline time.Duration // time to read one file
}

// DefaultLimits are the limits of an upload.
var DefaultLimits = Limits{
	MaxCases:      10000,
	MaxDepth:      32,
	MaxNameBytes:  1024,
	MaxMessage:    1024,
	MaxDetails:    16 * 1024,
	ParseDeadline: 10 * time.Second,
}

// Case is one test case of a file.
type Case struct {
	Suite    string
	Name     string
	Status   Status
	Duration time.Duration
	Message  string
	Details  string
}

var (
	ErrTooManyCases = errors.New("too many test cases")
	ErrTooDeep      = errors.New("elements nested too deeply")
	ErrTimeout      = errors.New("parsing took too long")
	ErrNotJUnit     = errors.New("not a JUnit XML file")
)

type junitResult struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
	Text    string `xml:",chardata"`
}

type junitCase struct {
	Name      string        `xml:"name,attr"`
	Classname string        `xml:"classname,attr"`
	Time      string        `xml:"time,attr"`
	Failure   []junitResult `xml:"failure"`
	Error     []junitResult `xml:"error"`
	Skipped   *junitResult  `xml:"skipped"`
}

// ParseJUnit reads a JUnit XML file: a <testsuites> or <testsuite> root, suites may be nested. The decoder never
// resolves external entities or DTDs; the caller bounds the size of r.
func ParseJUnit(ctx context.Context, r io.Reader, limits Limits) ([]Case, error) {
	ctx, cancel := context.WithTimeout(ctx, limits.ParseDeadline)
	defer cancel()

	d := xml.NewDecoder(r)
	d.Strict = true
	d.Entity = nil // only the predefined entities
	d.CharsetReader = nil

	var cases []Case
	var suites []string
	depth, tokens, sawRoot := 0, 0, false
	for {
		tokens++
		if tokens%1000 == 0 && ctx.Err() != nil {
			return nil, ErrTimeout
		}
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrNotJUnit, err)
		}
		switch t := tok.(type) {
		case xml.Directive:
			// a DOCTYPE could declare entities; JUnit files have none
			return nil, fmt.Errorf("%w: DTD not allowed", ErrNotJUnit)
		case xml.StartElement:
			depth++
			if depth > limits.MaxDepth {
				return nil, ErrTooDeep
			}
			name := t.Name.Local
			if depth == 1 {
				if name != "testsuites" && name != "testsuite" {
					return nil, fmt.Errorf("%w: root element %q", ErrNotJUnit, cut(name, 64))
				}
				sawRoot = true
			}
			switch name {
			case "testsuite":
				suites = append(suites, attr(t, "name"))
			case "testcase":
				var jc junitCase
				if err := d.DecodeElement(&jc, &t); err != nil {
					return nil, fmt.Errorf("%w: %v", ErrNotJUnit, err)
				}
				depth--
				if len(cases) >= limits.MaxCases {
					return nil, ErrTooManyCases
				}
				suite := jc.Classname
				if suite == "" && len(suites) > 0 {
					suite = suites[len(suites)-1]
				}
				cases = append(cases, toCase(jc, suite, limits))
			default:
				if depth > 1 {
					// properties, system-out and the like: not kept
					if err := d.Skip(); err != nil {
						return nil, fmt.Errorf("%w: %v", ErrNotJUnit, err)
					}
					depth--
				}
			}
		case xml.EndElement:
			if t.Name.Local == "testsuite" && len(suites) > 0 {
				suites = suites[:len(suites)-1]
			}
			depth--
		}
	}
	if !sawRoot {
		return nil, ErrNotJUnit
	}
	return cases, nil
}

func toCase(jc junitCase, suite string, limits Limits) Case {
	c := Case{
		Suite:    cut(strings.TrimSpace(suite), limits.MaxNameBytes),
		Name:     cut(strings.TrimSpace(jc.Name), limits.MaxNameBytes),
		Status:   StatusPassed,
		Duration: parseSeconds(jc.Time),
	}
	var res *junitResult
	switch {
	case len(jc.Failure) > 0:
		c.Status, res = StatusFailed, &jc.Failure[0]
	case len(jc.Error) > 0:
		c.Status, res = StatusError, &jc.Error[0]
	case jc.Skipped != nil:
		c.Status, res = StatusSkipped, jc.Skipped
	}
	if res != nil {
		msg := res.Message
		if msg == "" {
			msg = res.Type
		}
		c.Message = cut(strings.TrimSpace(msg), limits.MaxMessage)
		c.Details = cut(strings.TrimSpace(res.Text), limits.MaxDetails)
	}
	return c
}

// MaxDuration is the longest duration of one test case; a longer one is stored as this, so no sum overflows.
const MaxDuration = 24 * time.Hour

// parseSeconds reads a JUnit time attribute ("1.25", sometimes "1,250.5"), at most MaxDuration; anything else is 0.
func parseSeconds(s string) time.Duration {
	f, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(s), ",", ""), 64)
	if err != nil || !(f >= 0) {
		return 0
	}
	if f >= MaxDuration.Seconds() {
		return MaxDuration
	}
	return time.Duration(f * float64(time.Second))
}

func attr(t xml.StartElement, name string) string {
	for _, a := range t.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// cut shortens s to at most n bytes without splitting a UTF-8 sequence.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 {
		if r, size := utf8.DecodeLastRuneInString(s); r != utf8.RuneError || size > 1 {
			break
		}
		s = s[:len(s)-1]
	}
	return s
}
