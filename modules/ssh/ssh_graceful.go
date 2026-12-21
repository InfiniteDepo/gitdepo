// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package ssh

import (
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"

	"github.com/gliderlabs/ssh"
)

func listen(server *ssh.Server, name string) {
	gracefulServer := graceful.NewServer("tcp", server.Addr, name)
	gracefulServer.PerWriteTimeout = setting.SSH.PerWriteTimeout
	gracefulServer.PerWritePerKbTimeout = setting.SSH.PerWritePerKbTimeout

	err := gracefulServer.ListenAndServe(server.Serve, setting.SSH.UseProxyProtocol)
	if err != nil {
		select {
		case <-graceful.GetManager().IsShutdown():
			logger.Critical("Failed to start %s: %v", name, err)
		default:
			log.Fatal("Failed to start %s: %v", name, err)
		}
	}
	logger.Info("%s: %s Closed", name, server.Addr)
}

// builtinUnused informs our cleanup routine that we will not be using a ssh port, nor the Bitbucket one
func builtinUnused() {
	graceful.GetManager().InformCleanup()
	bitbucketUnused()
}

// bitbucketUnused informs our cleanup routine that we will not be using the Bitbucket ssh port
func bitbucketUnused() {
	graceful.GetManager().InformCleanup()
}
