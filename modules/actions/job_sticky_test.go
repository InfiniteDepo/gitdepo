// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"fmt"
	"testing"

	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobParserKeepsSticky(t *testing.T) {
	workflow := `
on: push
jobs:
  plain:
    runs-on: docker
    steps: [{run: echo}]
  off:
    runs-on: docker
    sticky: false
    steps: [{run: echo}]
  on:
    runs-on: docker
    sticky: true
    steps: [{run: echo}]
  fail:
    runs-on: docker
    sticky: {fallback: fail}
    steps: [{run: echo}]
  any:
    runs-on: docker
    sticky:
      fallback: any
    steps: [{run: echo}]
  matrix:
    runs-on: docker
    sticky: true
    strategy:
      matrix:
        target: [a, b]
    steps: [{run: echo}]
`
	sws, err := JobParser([]byte(workflow))
	require.NoError(t, err)
	got := map[string][]*JobSticky{}
	for _, sw := range sws {
		id, _ := sw.Job()
		sticky, err := GetJobSticky(sw)
		require.NoError(t, err)
		got[id] = append(got[id], sticky)
	}
	assert.Equal(t, []*JobSticky{nil}, got["plain"])
	assert.Equal(t, []*JobSticky{nil}, got["off"])
	assert.Equal(t, []*JobSticky{{Fallback: StickyFallbackFail}}, got["on"])
	assert.Equal(t, []*JobSticky{{Fallback: StickyFallbackFail}}, got["fail"])
	assert.Equal(t, []*JobSticky{{Fallback: StickyFallbackAny}}, got["any"])
	assert.Equal(t, []*JobSticky{{Fallback: StickyFallbackFail}, {Fallback: StickyFallbackFail}}, got["matrix"], "every job of a matrix is sticky")

	// SetJob drops the key, so the payload a runner gets has none
	for _, sw := range sws {
		id, job := sw.Job()
		require.NoError(t, sw.SetJob(id, job))
		sticky, err := GetJobSticky(sw)
		require.NoError(t, err)
		assert.Nil(t, sticky, id)
	}
}

func TestJobParserRefusesBadSticky(t *testing.T) {
	for name, sticky := range map[string]string{
		"string":       `sticky: yes-please`,
		"expression":   `sticky: ${{ vars.STICKY }}`,
		"list":         `sticky: [true]`,
		"unknown key":  `sticky: {group: build}`,
		"bad fallback": `sticky: {fallback: later}`,
		"nested value": `sticky: {fallback: [any]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := JobParser([]byte("on: push\njobs:\n  a:\n    runs-on: docker\n    " + sticky + "\n    steps: [{run: echo}]\n"))
			require.ErrorIs(t, err, util.ErrInvalidArgument)
		})
	}
	t.Run("reusable workflow call", func(t *testing.T) {
		_, err := JobParser([]byte("on: push\njobs:\n  a:\n    uses: ./.forgejo/workflows/b.yml\n    sticky: true\n"))
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	})
}

func TestReadWorkflowStrictSticky(t *testing.T) {
	_, err := ReadWorkflowStrict([]byte(`on: push
jobs:
  build:
    runs-on: docker
    sticky: {fallback: any}
    steps: [{run: echo}]
`))
	require.NoError(t, err)

	_, err = ReadWorkflowStrict([]byte(`on: push
jobs:
  build:
    runs-on: docker
    sticky: sometimes
    steps: [{run: echo}]
`))
	require.ErrorContains(t, err, "sticky must be")

	// other schema errors are still found
	_, err = ReadWorkflowStrict([]byte(`on: push
jobs:
  build:
    runs-on: docker
    sticky: true
    stepz: [{run: echo}]
`))
	require.Error(t, err)
}

func TestReadWorkflowStrictStickyLines(t *testing.T) {
	// the line numbers of what is read are those of the file, with or without sticky
	w, err := ReadWorkflowStrict([]byte(`jobs:

  build:
    sticky: true
    runs-on: docker
    steps: [{run: echo}]

on: push
`))
	require.NoError(t, err)
	assert.Equal(t, 8, w.RawOn.Line)
	assert.Equal(t, 5, w.Jobs["build"].RawRunsOn.Line)

	file := `on: push
jobs:

  build:
    runs-on: docker
    %s
    steps: [{run: echo}]

  test:
    runs-on: docker
    stepz: [{run: echo}]
`
	_, want := ReadWorkflowStrict(fmt.Appendf(nil, file, "# not sticky"))
	require.Error(t, want)
	_, err = ReadWorkflowStrict(fmt.Appendf(nil, file, "sticky: true"))
	require.Error(t, err)
	assert.Equal(t, want.Error(), err.Error(), "a schema error names the line of the file")
}

func TestStickyAliases(t *testing.T) {
	workflow := []byte(`on: push
jobs:
  build:
    runs-on: docker
    sticky: &sticky {fallback: any}
    steps: [{run: echo}]
  test:
    runs-on: docker
    sticky: *sticky
    steps: [{run: echo}]
`)
	sws, err := JobParser(workflow)
	require.NoError(t, err)
	for _, sw := range sws {
		id, _ := sw.Job()
		sticky, err := GetJobSticky(sw)
		require.NoError(t, err)
		assert.Equal(t, &JobSticky{Fallback: StickyFallbackAny}, sticky, id)
	}
	_, err = ReadWorkflowStrict(workflow)
	require.NoError(t, err)
}
