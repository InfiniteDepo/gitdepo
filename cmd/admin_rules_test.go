// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	git_model "forgejo.org/models/git"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConvertDevSenseiCmd(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "devsensei.yaml")
	require.NoError(t, os.WriteFile(in, []byte(`workflows:
  - conditions: ["destination = 'main'"]
    merge-checks: [{minimum-approvals: 2}, {team-approval: {teams: all}}]
    actions:
      - add-reviewers: {members: ["@alice", "bob@example.com"]}
`), 0o644))
	app := NewMainApp("version", "version-extra")

	r, err := runTestApp(app, "./gitea", "admin", "rules", "convert-devsensei", in)
	require.NoError(t, err)
	assert.Equal(t, "not mapped: workflows[0].merge-checks[1].team-approval: the rules file has no team approval\n"+
		"not mapped: workflows[0].actions[0].add-reviewers.members: bob@example.com: no user has this e-mail address; put the user's name instead\n", r.Stderr)
	f, problems := git_model.ParseRulesFile([]byte(r.Stdout))
	require.Empty(t, problems)
	assert.EqualValues(t, 2, f.Branches[0].Checks.MinApprovals)
	assert.Equal(t, []string{"@alice"}, f.DefaultReviewers[0].Reviewers)

	out := filepath.Join(dir, "rules.yaml")
	r, err = runTestApp(NewMainApp("version", "version-extra"), "./gitea", "admin", "rules", "convert-devsensei", "-o", out, in)
	require.NoError(t, err)
	assert.Empty(t, r.Stdout)
	written, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Contains(t, string(written), "minApprovals: 2")
	assert.Contains(t, string(written), "# - not mapped: workflows[0].merge-checks[1].team-approval")

	_, err = runTestApp(NewMainApp("version", "version-extra"), "./gitea", "admin", "rules", "convert-devsensei", "-o", out, in)
	require.ErrorContains(t, err, "exists: use --force to replace it")
	require.NoError(t, os.WriteFile(out, []byte("old"), 0o600))
	_, err = runTestApp(NewMainApp("version", "version-extra"), "./gitea", "admin", "rules", "convert-devsensei", "--force", "-o", out, in)
	require.NoError(t, err)
	written, err = os.ReadFile(out)
	require.NoError(t, err)
	assert.Contains(t, string(written), "minApprovals: 2", "--force replaces it")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "no temporary file is left")

	require.NoError(t, os.WriteFile(in, bytes.Repeat([]byte("#"), 10<<20), 0o644))
	_, err = runTestApp(NewMainApp("version", "version-extra"), "./gitea", "admin", "rules", "convert-devsensei", in)
	require.ErrorContains(t, err, "larger than 256 KiB")

	require.NoError(t, os.WriteFile(in, []byte("workflows: {}"), 0o644))
	_, err = runTestApp(NewMainApp("version", "version-extra"), "./gitea", "admin", "rules", "convert-devsensei", in)
	require.ErrorContains(t, err, "workflows must be a list")
	_, err = runTestApp(NewMainApp("version", "version-extra"), "./gitea", "admin", "rules", "convert-devsensei")
	require.ErrorContains(t, err, "name one devsensei.yaml")
}
