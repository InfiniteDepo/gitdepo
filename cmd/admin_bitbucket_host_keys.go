// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/ssh"

	"github.com/urfave/cli/v3"
	gossh "golang.org/x/crypto/ssh"
)

func subcmdBitbucketHostKeys() *cli.Command {
	return &cli.Command{
		Name:  "bitbucket-host-keys",
		Usage: "Import the SSH host keys of a Bitbucket Data Center server for the Bitbucket SSH listener",
		Description: "Reads the private host keys (Bitbucket's shared/config/ssh-server-keys.pem, or OpenSSH key files) and " +
			"writes them to [ssh.bitbucket] HOST_KEYS_PATH, so that the known_hosts entries of the Bitbucket server keep " +
			"working. The server loads them when it starts. Prints the known_hosts lines of the imported keys.",
		Before: noDanglingArgs,
		Action: runBitbucketHostKeys,
		Flags: []cli.Flag{
			&cli.StringSliceFlag{Name: "file", Usage: "File holding private host keys (repeatable)", Required: true},
			&cli.StringFlag{Name: "host", Usage: "Host name for the printed known_hosts lines (default SSH_DOMAIN)"},
			&cli.BoolFlag{Name: "replace", Usage: "Replace the host keys imported before"},
		},
	}
}

func runBitbucketHostKeys(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	if err := initDB(ctx); err != nil {
		return err
	}

	keys := map[string]any{}
	for _, file := range c.StringSlice("file") {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		parsed, err := ssh.ParseHostKeys(data)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		for name, key := range parsed {
			if _, ok := keys[name]; ok {
				return fmt.Errorf("%s: more than one %s host key", file, name)
			}
			keys[name] = key
		}
	}

	var pubs []gossh.PublicKey
	if err := db.WithTx(audit_model.WithCLI(ctx), func(ctx context.Context) error {
		fingerprints := make([]string, 0, len(keys))
		for _, key := range keys {
			signer, err := gossh.NewSignerFromKey(key)
			if err != nil {
				return err
			}
			fingerprints = append(fingerprints, gossh.FingerprintSHA256(signer.PublicKey()))
		}
		slices.Sort(fingerprints)
		if err := audit_model.Record(ctx, audit_model.Event{
			Action: "admin.ssh_host_keys.imported", Result: audit_model.ResultSuccess, TargetType: "ssh_host_key",
			TargetName: "bitbucket", Data: map[string]any{"listener": "bitbucket", "fingerprints": fingerprints, "replaced": c.Bool("replace")},
		}); err != nil {
			return err
		}
		var err error
		pubs, err = ssh.WriteHostKeys(setting.SSHBitbucket.HostKeysPath, keys, c.Bool("replace"))
		return err
	}); err != nil {
		return err
	}

	host := c.String("host")
	if host == "" {
		host = setting.SSH.Domain
	}
	if host == "" {
		return errors.New("no host for the known_hosts lines: set --host")
	}
	fmt.Fprintf(c.Root().Writer, "Imported %d host keys into %s; restart the server to use them.\n", len(pubs), setting.SSHBitbucket.HostKeysPath)
	if setting.SSHBitbucket.ListenPort != 22 {
		host = "[" + host + "]:" + strconv.Itoa(setting.SSHBitbucket.ListenPort)
	}
	for _, pub := range pubs {
		fmt.Fprintf(c.Root().Writer, "%s %s", host, gossh.MarshalAuthorizedKey(pub))
	}
	return nil
}
