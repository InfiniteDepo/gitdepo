// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"path/filepath"
	"testing"

	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadSSHBitbucket(t *testing.T) {
	defer test.MockVariableValue(&SSH, SSH)()
	defer test.MockVariableValue(&SSHBitbucket, SSHBitbucket)()
	defer test.MockVariableValue(&AppDataPath, "/data")()

	cfg, err := NewConfigProviderFromData(`
[server]
SSH_LISTEN_HOST = 10.0.0.1
`)
	require.NoError(t, err)
	loadSSHFrom(cfg)
	assert.False(t, SSHBitbucket.Enabled, "off unless set")
	assert.Equal(t, 7999, SSHBitbucket.ListenPort)
	assert.Equal(t, "10.0.0.1", SSHBitbucket.ListenHost)
	assert.Equal(t, filepath.Join("/data", "ssh", "bitbucket"), SSHBitbucket.HostKeysPath)
	assert.Equal(t, 2048, SSH.MinimumRSAKeySize)

	cfg, err = NewConfigProviderFromData(`
[server]
START_SSH_SERVER = true
SSH_SERVER_MINIMUM_RSA_KEY_SIZE = 3072
[ssh.bitbucket]
ENABLED = true
LISTEN_HOST = 0.0.0.0
LISTEN_PORT = 7998
HOST_KEYS_PATH = /etc/gitdepo/bitbucket
`)
	require.NoError(t, err)
	loadSSHFrom(cfg)
	assert.True(t, SSHBitbucket.Enabled)
	assert.Equal(t, 7998, SSHBitbucket.ListenPort)
	assert.Equal(t, "0.0.0.0", SSHBitbucket.ListenHost)
	assert.Equal(t, "/etc/gitdepo/bitbucket", SSHBitbucket.HostKeysPath)
	assert.Equal(t, 3072, SSH.MinimumRSAKeySize)
}
