// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

// GitPods is the [git_pods] section: project Git pods on Kubernetes (docs/git-pods.md). With ENABLED, the main
// instances run git over HTTP for repositories on a project share (p-...) in that project's Git pods, and one of them
// (the leader) keeps a PVC, a Deployment and a Service per project share in NAMESPACE.
var GitPods = struct {
	Enabled      bool
	Namespace    string // empty: the namespace of the service account the instance runs as
	Instance     string // value of the app.kubernetes.io/instance label of every object the controller makes
	Image        string
	StorageClass string
	// PersistentVolumes binds each project's PVC to a PersistentVolume the operator created, <namespace>-<share>,
	// instead of having STORAGE_CLASS provision one: the controller never needs a cluster role, and the PV can point
	// at storage gitdepo created itself (an Azure Files share of an organization's account).
	PersistentVolumes bool
	StorageSize       string
	Port              int
	MainURL           string // LOCAL_ROOT_URL of the Git pods: where their hooks reach the internal API
	SecretName        string // Secret holding TOKEN_KEY, for the Git pods' environment
	TokenKey          string // signs the tokens between main instances and Git pods (modules/gitpod)
	ReconcileInterval time.Duration
}{
	Port: 3000,
}

var gitPodsNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

func loadGitPodsFrom(rootCfg ConfigProvider) error {
	sec := rootCfg.Section("git_pods")
	GitPods.Enabled = sec.Key("ENABLED").MustBool(false)
	GitPods.Namespace = sec.Key("NAMESPACE").String()
	GitPods.Instance = sec.Key("INSTANCE").MustString("gitdepo")
	GitPods.Image = sec.Key("IMAGE").String()
	GitPods.StorageClass = sec.Key("STORAGE_CLASS").String()
	GitPods.PersistentVolumes = sec.Key("PERSISTENT_VOLUMES").MustBool(false)
	GitPods.StorageSize = sec.Key("STORAGE_SIZE").MustString("100Gi")
	GitPods.Port = sec.Key("PORT").MustInt(3000)
	GitPods.MainURL = sec.Key("MAIN_URL").String()
	GitPods.SecretName = sec.Key("SECRET_NAME").String()
	GitPods.TokenKey = sec.Key("TOKEN_KEY").String()
	var err error
	if GitPods.ReconcileInterval, err = sec.Key("RECONCILE_INTERVAL").MustDuration(30 * time.Second); err != nil {
		return fmt.Errorf("[git_pods] RECONCILE_INTERVAL: %w", err)
	}
	if !GitPods.Enabled {
		return nil
	}
	switch {
	case GitPods.Image == "", GitPods.MainURL == "", GitPods.SecretName == "":
		return errors.New("[git_pods] ENABLED needs IMAGE, MAIN_URL and SECRET_NAME")
	case GitPods.PersistentVolumes == (GitPods.StorageClass != ""):
		return errors.New("[git_pods] ENABLED needs either STORAGE_CLASS or PERSISTENT_VOLUMES = true")
	case RepoStorage.Provider == "azure" && !GitPods.PersistentVolumes:
		// a StorageClass would make a new share per PVC: the Git pods wouldn't see the share gitdepo created
		return errors.New("[git_pods] with [repository] STORAGE_PROVIDER = azure needs PERSISTENT_VOLUMES = true")
	case len(GitPods.TokenKey) < 32:
		return errors.New("[git_pods] ENABLED needs a TOKEN_KEY of at least 32 characters")
	case !gitPodsNamePattern.MatchString(GitPods.Instance), GitPods.StorageClass != "" && !gitPodsNamePattern.MatchString(GitPods.StorageClass),
		!gitPodsNamePattern.MatchString(GitPods.SecretName), GitPods.Namespace != "" && !gitPodsNamePattern.MatchString(GitPods.Namespace):
		return errors.New("[git_pods] NAMESPACE, INSTANCE, STORAGE_CLASS and SECRET_NAME must be Kubernetes names")
	case GitPods.Port < 1 || GitPods.Port > 65535, GitPods.ReconcileInterval < time.Second:
		return errors.New("[git_pods] PORT must be a port and RECONCILE_INTERVAL at least 1s")
	}
	return nil
}
