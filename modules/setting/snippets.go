// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import "forgejo.org/modules/log"

// Snippets settings ([snippets]): small versioned sets of files owned by a user or an organization
var Snippets = struct {
	Enabled     bool  `ini:"ENABLED"`
	AllowPublic bool  `ini:"ALLOW_PUBLIC"`
	MaxSize     int64 `ini:"-"`             // bytes: the files of a revision together, and the repository on disk
	MaxFiles    int   `ini:"MAX_FILES"`     // entries of a revision's tree, directories included
	MaxPerOwner int   `ini:"MAX_PER_OWNER"` // snippets of one user or organization
}{
	Enabled:     true,
	AllowPublic: true,
	MaxFiles:    50,
	MaxPerOwner: 1000,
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
	if Snippets.MaxFiles <= 0 || Snippets.MaxPerOwner <= 0 {
		log.Fatal("[snippets] MAX_FILES and MAX_PER_OWNER must be positive")
	}
}
