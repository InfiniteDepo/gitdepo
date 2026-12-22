// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"testing"
	"time"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
)

func TestPackCacheEnv(t *testing.T) {
	env := []string{"HOME=/h", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=a.b", "GIT_CONFIG_VALUE_0=c"}
	assert.Equal(t, env, PackCacheEnv(env), "the cache off changes nothing")

	defer test.MockVariableValue(&setting.GitCache.Enabled, true)()
	defer test.MockVariableValue(&setting.GitCache.Path, "/cache dir")()
	defer test.MockVariableValue(&setting.GitCache.MaxSize, int64(1000))()
	defer test.MockVariableValue(&setting.GitCache.MaxAge, time.Hour)()
	got := PackCacheEnv(env)
	assert.Equal(t, []string{
		"HOME=/h", "GIT_CONFIG_KEY_0=a.b", "GIT_CONFIG_VALUE_0=c",
		"GIT_CONFIG_KEY_1=uploadpack.packObjectsHook",
		`GIT_CONFIG_VALUE_1=` + packCacheHookBinary() + ` hook pack-objects --dir="/cache dir" --max-size=1000 --max-age=1h0m0s --git=` + GitExecutable + ` --`,
		"GIT_CONFIG_COUNT=2",
	}, got)
}
