// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"fmt"
)

// GlobalLock is the [global_lock] section: where the locks live that must hold across every process of an
// installation (modules/globallock). "memory" holds them within one process, "redis" across all processes that
// use the same Redis.
var GlobalLock = struct {
	ServiceType        string
	ServiceConnStr     string
	AllowLocalBackends bool // with redis, start although queues, sessions, cache or storage are local (CheckSharedBackends)
}{
	ServiceType: "memory",
}

func loadGlobalLockFrom(rootCfg ConfigProvider) error {
	sec := rootCfg.Section("global_lock")
	GlobalLock.ServiceType = sec.Key("SERVICE_TYPE").MustString("memory")
	GlobalLock.ServiceConnStr = sec.Key("SERVICE_CONN_STR").String()
	GlobalLock.AllowLocalBackends = sec.Key("ALLOW_LOCAL_BACKENDS").MustBool(false)
	switch GlobalLock.ServiceType {
	case "memory":
	case "redis":
		if GlobalLock.ServiceConnStr == "" {
			return errors.New("[global_lock] SERVICE_CONN_STR is required for SERVICE_TYPE = redis")
		}
	default:
		return fmt.Errorf("[global_lock] unknown SERVICE_TYPE %q: memory or redis", GlobalLock.ServiceType)
	}
	return nil
}
