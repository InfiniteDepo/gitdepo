// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"forgejo.org/modules/json"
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
	TokenKey          string // main instances only: the keys of every share's Git pods derive from it (modules/gitpod)
	ShareKey          string // a Git pod only: the key of its own share, from the Secret the controller made
	ReconcileInterval time.Duration
	// Resources of a Git pod's container, as Kubernetes takes them: {"requests": {"cpu": "100m"}, "limits": {...}}
	Resources map[string]map[string]string
}{
	Port: 3000,
}

var (
	gitPodsNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	// the instance starts every object name (a Service name starts with a letter) and leaves room for the share
	gitPodsInstancePattern = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,14}[a-z0-9])?$`)
)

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
	GitPods.TokenKey = sec.Key("TOKEN_KEY").String()
	GitPods.ShareKey = sec.Key("SHARE_KEY").String()
	var err error
	if GitPods.ReconcileInterval, err = sec.Key("RECONCILE_INTERVAL").MustDuration(30 * time.Second); err != nil {
		return fmt.Errorf("[git_pods] RECONCILE_INTERVAL: %w", err)
	}
	GitPods.Resources = map[string]map[string]string{"requests": {"cpu": "100m", "memory": "256Mi"}, "limits": {"memory": "2Gi"}}
	if raw := sec.Key("RESOURCES").String(); raw != "" {
		GitPods.Resources = nil
		if err := json.Unmarshal([]byte(raw), &GitPods.Resources); err != nil {
			return fmt.Errorf("[git_pods] RESOURCES must be JSON like {\"requests\": {\"cpu\": \"100m\"}}: %w", err)
		}
	}
	if !GitPods.Enabled {
		return nil
	}
	switch {
	case GitPods.Image == "", GitPods.MainURL == "":
		return errors.New("[git_pods] ENABLED needs IMAGE and MAIN_URL")
	case GitPods.PersistentVolumes == (GitPods.StorageClass != ""):
		return errors.New("[git_pods] ENABLED needs either STORAGE_CLASS or PERSISTENT_VOLUMES = true")
	case RepoStorage.Provider == "azure" && !GitPods.PersistentVolumes:
		// a StorageClass would make a new share per PVC: the Git pods wouldn't see the share gitdepo created
		return errors.New("[git_pods] with [repository] STORAGE_PROVIDER = azure needs PERSISTENT_VOLUMES = true")
	case len(GitPods.TokenKey) < 32:
		return errors.New("[git_pods] ENABLED needs a TOKEN_KEY of at least 32 characters")
	case !gitPodsInstancePattern.MatchString(GitPods.Instance):
		return errors.New("[git_pods] INSTANCE must be a Kubernetes name of at most 16 characters starting with a letter")
	case GitPods.StorageClass != "" && !gitPodsNamePattern.MatchString(GitPods.StorageClass),
		GitPods.Namespace != "" && !gitPodsNamePattern.MatchString(GitPods.Namespace):
		return errors.New("[git_pods] NAMESPACE and STORAGE_CLASS must be Kubernetes names")
	case GitPods.Port < 1 || GitPods.Port > 65535, GitPods.ReconcileInterval < time.Second:
		return errors.New("[git_pods] PORT must be a port and RECONCILE_INTERVAL at least 1s")
	}
	return nil
}
