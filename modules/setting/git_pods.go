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

// Git pod share kinds of [git_pods] SHARE_KINDS: project shares (p-...), organizations' direct shares
// (o-<id>-direct) and personal shares (u-<id>).
const (
	GitPodShareProject   = "project"
	GitPodShareOrgDirect = "org_direct"
	GitPodSharePersonal  = "personal"
)

// GitPodMinIdleTimeout is the shortest idle time of a share (IDLE_TIMEOUT, PERSONAL_IDLE_TIMEOUT, a project's own):
// git requests in flight record their activity about once a minute.
const GitPodMinIdleTimeout = 10 * time.Minute

// GitPods is the [git_pods] section: Git pods on Kubernetes (docs/git-pods.md). With ENABLED, the main instances run
// git over HTTP for repositories on a share of one of SHARE_KINDS (project shares by default) in that share's Git
// pods, and one of them (the leader) keeps a PVC, a Deployment and a Service per such share in NAMESPACE.
var GitPods = struct {
	Enabled bool
	// ShareKinds are the kinds of shares that get Git pods (GitPodShareProject, ...)
	ShareKinds   map[string]bool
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
	ShareKey          string // a Git pod only: the key of its own share, from gitpod.ShareKeyEnv (never from an ini file)
	ReconcileInterval time.Duration
	// IdleTimeout scales a share's Git pods to zero after this long without git traffic (0: never)
	IdleTimeout time.Duration
	// PersonalIdleTimeout is IdleTimeout for personal shares (u-...), which are many and mostly idle
	PersonalIdleTimeout time.Duration
	// WakeTimeout is how long a git request waits for a share's Git pods scaled to zero to be ready
	WakeTimeout time.Duration
	// MinReplicas is how many Git pods a share runs while it isn't scaled to zero: 2 or more keep git up through the
	// loss of a pod, a node or a zone (each pod serves every repository of the share)
	MinReplicas int
	// AutoscaleMaxReplicas > 1 adds a HorizontalPodAutoscaler per share, from MinReplicas to this many pods on CPU (0: none)
	AutoscaleMaxReplicas int
	AutoscaleCPUPercent  int
	// MaxOperations is how many of the main instances' operations (archives, diffs) a Git pod runs at once; more
	// are answered 503 and run in the main instance, so they never queue up behind each other or slow pushes down
	MaxOperations int
	// PushFacts makes the main instances check a push from facts its hook sends (git.PushFact) instead of reading the
	// pushed commits from the repository's disk
	PushFacts bool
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
	GitPods.ShareKinds = map[string]bool{}
	if !sec.HasKey("SHARE_KINDS") { // before sec.Key, which adds it
		GitPods.ShareKinds[GitPodShareProject] = true
	}
	for _, kind := range sec.Key("SHARE_KINDS").Strings(",") {
		switch kind {
		case GitPodShareProject, GitPodShareOrgDirect, GitPodSharePersonal:
			GitPods.ShareKinds[kind] = true
		default:
			return fmt.Errorf("[git_pods] SHARE_KINDS: unknown kind %q (project, org_direct, personal)", kind)
		}
	}
	GitPods.Namespace = sec.Key("NAMESPACE").String()
	GitPods.Instance = sec.Key("INSTANCE").MustString("gitdepo")
	GitPods.Image = sec.Key("IMAGE").String()
	GitPods.StorageClass = sec.Key("STORAGE_CLASS").String()
	GitPods.PersistentVolumes = sec.Key("PERSISTENT_VOLUMES").MustBool(false)
	GitPods.StorageSize = sec.Key("STORAGE_SIZE").MustString("100Gi")
	GitPods.Port = sec.Key("PORT").MustInt(3000)
	GitPods.MainURL = sec.Key("MAIN_URL").String()
	GitPods.TokenKey = sec.Key("TOKEN_KEY").String()
	var err error
	if GitPods.ReconcileInterval, err = sec.Key("RECONCILE_INTERVAL").MustDuration(30 * time.Second); err != nil {
		return fmt.Errorf("[git_pods] RECONCILE_INTERVAL: %w", err)
	}
	if GitPods.IdleTimeout, err = sec.Key("IDLE_TIMEOUT").MustDuration(2 * time.Hour); err != nil {
		return fmt.Errorf("[git_pods] IDLE_TIMEOUT: %w", err)
	}
	if GitPods.PersonalIdleTimeout, err = sec.Key("PERSONAL_IDLE_TIMEOUT").MustDuration(15 * time.Minute); err != nil {
		return fmt.Errorf("[git_pods] PERSONAL_IDLE_TIMEOUT: %w", err)
	}
	if GitPods.WakeTimeout, err = sec.Key("WAKE_TIMEOUT").MustDuration(time.Minute); err != nil {
		return fmt.Errorf("[git_pods] WAKE_TIMEOUT: %w", err)
	}
	GitPods.MinReplicas = sec.Key("MIN_REPLICAS").MustInt(1)
	GitPods.AutoscaleMaxReplicas = sec.Key("AUTOSCALE_MAX_REPLICAS").MustInt(0)
	GitPods.AutoscaleCPUPercent = sec.Key("AUTOSCALE_CPU_PERCENT").MustInt(80)
	GitPods.MaxOperations = sec.Key("MAX_OPERATIONS").MustInt(4)
	GitPods.PushFacts = sec.Key("PUSH_FACTS").MustBool(false)
	GitPods.Resources = map[string]map[string]string{"requests": {"cpu": "100m", "memory": "256Mi"}, "limits": {"memory": "2Gi"}}
	if raw := sec.Key("RESOURCES").String(); raw != "" {
		GitPods.Resources = nil
		if err := json.Unmarshal([]byte(raw), &GitPods.Resources); err != nil {
			return fmt.Errorf("[git_pods] RESOURCES must be JSON like {\"requests\": {\"cpu\": \"100m\"}}: %w", err)
		}
	}
	if GitPods.MaxOperations < 1 || GitPods.MaxOperations > 256 {
		return errors.New("[git_pods] MAX_OPERATIONS must be 1 to 256")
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
	case len(GitPods.ShareKinds) == 0:
		return errors.New("[git_pods] SHARE_KINDS must name at least one kind of share")
	case GitPods.IdleTimeout != 0 && GitPods.IdleTimeout < GitPodMinIdleTimeout,
		GitPods.PersonalIdleTimeout != 0 && GitPods.PersonalIdleTimeout < GitPodMinIdleTimeout:
		// git requests in flight touch their share about once a minute: the idle timeout must be well above that
		return errors.New("[git_pods] IDLE_TIMEOUT and PERSONAL_IDLE_TIMEOUT must be 0 (never) or at least 10m")
	case GitPods.WakeTimeout < time.Second || GitPods.WakeTimeout > 10*time.Minute:
		return errors.New("[git_pods] WAKE_TIMEOUT must be between 1s and 10m")
	case GitPods.MinReplicas < 1 || GitPods.MinReplicas > 100:
		return errors.New("[git_pods] MIN_REPLICAS must be 1 to 100")
	case GitPods.AutoscaleMaxReplicas != 0 && GitPods.AutoscaleMaxReplicas < GitPods.MinReplicas:
		return errors.New("[git_pods] AUTOSCALE_MAX_REPLICAS must be 0 (off) or at least MIN_REPLICAS")
	case GitPods.AutoscaleMaxReplicas < 0 || GitPods.AutoscaleMaxReplicas == 1 || GitPods.AutoscaleMaxReplicas > 100,
		GitPods.AutoscaleCPUPercent < 1 || GitPods.AutoscaleCPUPercent > 100:
		return errors.New("[git_pods] AUTOSCALE_MAX_REPLICAS must be 0 (off) or 2 to 100, AUTOSCALE_CPU_PERCENT 1 to 100")
	}
	return nil
}
