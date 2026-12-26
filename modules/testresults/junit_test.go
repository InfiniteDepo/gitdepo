// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package testresults

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shaped like Maven Surefire's TEST-*.xml
const surefire = `<?xml version="1.0" encoding="UTF-8"?>
<testsuite xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" name="com.example.CalcTest" time="0.051" tests="4" errors="1" skipped="1" failures="1">
  <properties>
    <property name="java.version" value="21"/>
  </properties>
  <testcase name="adds" classname="com.example.CalcTest" time="0.002"/>
  <testcase name="divides" classname="com.example.CalcTest" time="0.010">
    <failure message="expected: &lt;2&gt; but was: &lt;3&gt;" type="org.opentest4j.AssertionFailedError">org.opentest4j.AssertionFailedError: expected: &lt;2&gt; but was: &lt;3&gt;
	at com.example.CalcTest.divides(CalcTest.java:21)</failure>
    <system-out><![CDATA[some output]]></system-out>
  </testcase>
  <testcase name="crashes" classname="com.example.CalcTest" time="1,000.5">
    <error type="java.lang.NullPointerException">java.lang.NullPointerException
	at com.example.Calc.run(Calc.java:5)</error>
  </testcase>
  <testcase name="later" classname="com.example.CalcTest" time="0">
    <skipped message="not ready"/>
  </testcase>
</testsuite>`

// shaped like pytest's --junitxml and go-junit-report: a testsuites root, nested suite, no classname
const nested = `<testsuites name="all">
  <testsuite name="pkg/a">
    <testsuite name="pkg/a/sub">
      <testcase name="TestInner" time="0.5"/>
    </testsuite>
    <testcase name="TestOuter" time="x"/>
  </testsuite>
</testsuites>`

func TestParseJUnit(t *testing.T) {
	cases, err := ParseJUnit(t.Context(), strings.NewReader(surefire), DefaultLimits)
	require.NoError(t, err)
	require.Len(t, cases, 4)

	assert.Equal(t, Case{Suite: "com.example.CalcTest", Name: "adds", Status: StatusPassed, Duration: 2 * time.Millisecond}, cases[0])
	assert.Equal(t, StatusFailed, cases[1].Status)
	assert.Equal(t, "expected: <2> but was: <3>", cases[1].Message)
	assert.Contains(t, cases[1].Details, "CalcTest.java:21")
	assert.Equal(t, StatusError, cases[2].Status)
	assert.Equal(t, "java.lang.NullPointerException", cases[2].Message, "the type stands in for a missing message")
	assert.Equal(t, 1000500*time.Millisecond, cases[2].Duration)
	assert.Equal(t, StatusSkipped, cases[3].Status)
	assert.Equal(t, "not ready", cases[3].Message)

	cases, err = ParseJUnit(t.Context(), strings.NewReader(nested), DefaultLimits)
	require.NoError(t, err)
	require.Len(t, cases, 2)
	assert.Equal(t, "pkg/a/sub", cases[0].Suite)
	assert.Equal(t, "pkg/a", cases[1].Suite, "the inner suite ended")
	assert.Equal(t, time.Duration(0), cases[1].Duration)
}

func TestParseJUnitRefused(t *testing.T) {
	for name, doc := range map[string]string{
		"not xml":    "hello",
		"empty":      "",
		"other root": `<html><testcase name="x"/></html>`,
		"unclosed":   `<testsuite><testcase name="x">`,
		"doctype":    `<!DOCTYPE testsuite [<!ENTITY a "aaaa">]><testsuite><testcase name="&a;"/></testsuite>`,
		"external":   `<!DOCTYPE testsuite SYSTEM "file:///etc/passwd"><testsuite/>`,
		"entity":     `<testsuite><testcase name="&xxe;"/></testsuite>`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseJUnit(t.Context(), strings.NewReader(doc), DefaultLimits)
			assert.ErrorIs(t, err, ErrNotJUnit)
		})
	}
}

func TestParseJUnitLimits(t *testing.T) {
	limits := DefaultLimits
	limits.MaxCases = 2
	_, err := ParseJUnit(t.Context(), strings.NewReader(`<testsuite><testcase name="a"/><testcase name="b"/></testsuite>`), limits)
	require.NoError(t, err)
	_, err = ParseJUnit(t.Context(), strings.NewReader(`<testsuite><testcase name="a"/><testcase name="b"/><testcase name="c"/></testsuite>`), limits)
	require.ErrorIs(t, err, ErrTooManyCases)

	deep := "<testsuites>" + strings.Repeat("<testsuite>", 40) + strings.Repeat("</testsuite>", 40) + "</testsuites>"
	_, err = ParseJUnit(t.Context(), strings.NewReader(deep), DefaultLimits)
	require.ErrorIs(t, err, ErrTooDeep)

	limits = DefaultLimits
	limits.MaxNameBytes = 4
	limits.MaxDetails = 5
	cases, err := ParseJUnit(t.Context(), strings.NewReader(`<testsuite name="s"><testcase name="aéééé"><failure>0123456789</failure></testcase></testsuite>`), limits)
	require.NoError(t, err)
	assert.Equal(t, "aé", cases[0].Name, "cut without splitting a character")
	assert.Equal(t, "01234", cases[0].Details)

	for in, want := range map[string]time.Duration{"9e9": MaxDuration, "86400": MaxDuration, "1e400": 0, "NaN": 0, "-1": 0, "0.001": time.Millisecond} {
		assert.Equal(t, want, parseSeconds(in), in)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	many := "<testsuite>" + strings.Repeat(`<property/>`, 5000) + "</testsuite>"
	_, err = ParseJUnit(ctx, strings.NewReader(many), DefaultLimits)
	require.ErrorIs(t, err, ErrTimeout)
}
