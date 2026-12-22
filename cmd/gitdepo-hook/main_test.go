// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The hook binary starts on every push: it must not link the packages whose initialisation made the main binary's
// hooks slow (go-enry's data, chroma, jsonschema, bleve) or anything that brings them in (models, markup, services).
func TestLeanDependencies(t *testing.T) {
	// with the tags of the release images, which link more than a plain build (bindata, the sqlite driver)
	out, err := exec.Command("go", "list", "-deps", "-tags", "bindata sqlite sqlite_unlock_notify", ".").Output()
	require.NoError(t, err)
	deps := strings.Fields(string(out))
	require.Contains(t, deps, "forgejo.org/cmd/hook")
	for _, dep := range deps {
		for _, heavy := range []string{
			"forgejo.org/models/", "forgejo.org/services/", "forgejo.org/routers/", "forgejo.org/modules/markup",
			"forgejo.org/modules/indexer", "forgejo.org/modules/analyze", "github.com/go-enry/",
			"github.com/alecthomas/chroma", "github.com/santhosh-tekuri/jsonschema", "github.com/blevesearch/",
		} {
			if dep == "forgejo.org/models/perm" { // access mode constants of the serv client
				continue
			}
			assert.False(t, strings.HasPrefix(dep, heavy), "the hook binary links %s", dep)
		}
	}
}
