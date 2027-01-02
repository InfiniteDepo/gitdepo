// Copyright 2015 The Gogs Authors. All rights reserved.
// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"forgejo.org/modules/process"
)

// LoadPublicKeyContent will load the key from gpg
func (gpgSettings *GPGSettings) LoadPublicKeyContent() error {
	content, stderr, err := process.GetManager().Exec(
		"gpg -a --export",
		"gpg", "-a", "--export", gpgSettings.KeyID,
	)
	if err != nil {
		return fmt.Errorf("unable to get default signing key: %s, %s, %w", gpgSettings.KeyID, stderr, err)
	}
	gpgSettings.PublicKeyContent = content
	return nil
}

// GetDefaultPublicGPGKey will return and cache the default public GPG settings for this repository
func (repo *Repository) GetDefaultPublicGPGKey(forceUpdate bool) (*GPGSettings, error) {
	if repo.gpgSettings != nil && !forceUpdate {
		return repo.gpgSettings, nil
	}
	gpgSettings, err := defaultPublicGPGKey(repo.Ctx, repo.Path)
	if err != nil {
		return nil, err
	}
	repo.gpgSettings = gpgSettings
	return repo.gpgSettings, nil
}

var instanceGPGSettings struct {
	sync.Mutex
	settings *GPGSettings
	read     time.Time
}

// InstanceDefaultPublicGPGKey returns the default public GPG settings of the instance's own git config, which are
// those of every repository whose own config sets none: what a commit that came without its repository (from a Git
// pod) is checked against. They are read again after a minute.
func InstanceDefaultPublicGPGKey(ctx context.Context) (*GPGSettings, error) {
	instanceGPGSettings.Lock()
	defer instanceGPGSettings.Unlock()
	if instanceGPGSettings.settings != nil && time.Since(instanceGPGSettings.read) < time.Minute {
		return instanceGPGSettings.settings, nil
	}
	gpgSettings, err := defaultPublicGPGKey(ctx, HomeDir())
	if err != nil {
		return nil, err
	}
	instanceGPGSettings.settings, instanceGPGSettings.read = gpgSettings, time.Now()
	return gpgSettings, nil
}

// defaultPublicGPGKey returns the default public GPG settings of the git config that applies in dir.
func defaultPublicGPGKey(ctx context.Context, dir string) (*GPGSettings, error) {
	gpgSettings := &GPGSettings{
		Sign: true,
	}

	value, _, _ := NewCommand(ctx, "config", "--get", "commit.gpgsign").RunStdString(&RunOpts{Dir: dir})
	sign, valid := ParseBool(strings.TrimSpace(value))
	if !sign || !valid {
		gpgSettings.Sign = false
		return gpgSettings, nil
	}

	signingKey, _, _ := NewCommand(ctx, "config", "--get", "user.signingkey").RunStdString(&RunOpts{Dir: dir})
	gpgSettings.KeyID = strings.TrimSpace(signingKey)

	defaultEmail, _, _ := NewCommand(ctx, "config", "--get", "user.email").RunStdString(&RunOpts{Dir: dir})
	gpgSettings.Email = strings.TrimSpace(defaultEmail)

	defaultName, _, _ := NewCommand(ctx, "config", "--get", "user.name").RunStdString(&RunOpts{Dir: dir})
	gpgSettings.Name = strings.TrimSpace(defaultName)

	if err := gpgSettings.LoadPublicKeyContent(); err != nil {
		return nil, err
	}
	return gpgSettings, nil
}
