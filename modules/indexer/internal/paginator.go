// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package internal

import (
	"math"

	"forgejo.org/models/db"
)

// ParsePaginator parses a db.Paginator into a skip and limit
func ParsePaginator(paginator *db.ListOptions, engineMax ...int) (int, int) {
	// Use a very large number to indicate no limit
	unlimited := math.MaxInt32
	if len(engineMax) > 0 {
		// Some indexer engines have a limit on the page size, respect that
		unlimited = engineMax[0]
	}

	if paginator == nil || paginator.IsListAll() {
		// It shouldn't happen. In actual usage scenarios, there should not be requests to search all.
		// But if it does happen, respect it and return "unlimited".
		// And it's also useful for testing.
		return 0, unlimited
	}

	if paginator.PageSize == 0 {
		// Do not return any results when searching, it's used to get the total count only.
		return 0, 0
	}

	// the page size is the caller's (no MaxResponseItems cap: an API paginator is capped already), within the
	// engine's limit
	if paginator.PageSize < 0 {
		return paginator.GetSkipTake()
	}
	page, size := max(paginator.Page, 1), paginator.PageSize
	if size > unlimited {
		size = unlimited
	}
	if size > 0 && page-1 > math.MaxInt/2/size {
		return math.MaxInt / 2, size
	}
	return (page - 1) * size, size
}
