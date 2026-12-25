// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import "forgejo.org/modules/log"

// Snippets settings ([snippets]): small versioned sets of files owned by a user or an organization
var Snippets = struct {
	Enabled     bool  `ini:"ENABLED"`
	AllowPublic bool  `ini:"ALLOW_PUBLIC"`
	MaxSize     int64 `ini:"-"` // bytes of all files of one snippet together
}{
	Enabled:     true,
	AllowPublic: true,
}

func loadSnippetsFrom(rootCfg ConfigProvider) {
	sec := rootCfg.Section("snippets")
	mustMapSetting(rootCfg, "snippets", &Snippets)
	Snippets.MaxSize = 10 << 20
	if sec.HasKey("MAX_SIZE") {
		if Snippets.MaxSize = mustBytes(sec, "MAX_SIZE"); Snippets.MaxSize <= 0 {
			log.Fatal("[snippets] MAX_SIZE must be a positive size, such as 10 MiB")
		}
	}
}
