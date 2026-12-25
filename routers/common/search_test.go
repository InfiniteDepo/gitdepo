// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"testing"

	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/services/contexttest"

	"github.com/stretchr/testify/assert"
)

// Counts of only the best files of more matches say so on the page.
func TestCodeSearchFacetsPartial(t *testing.T) {
	for _, partial := range []bool{false, true} {
		ctx, _ := contexttest.MockContext(t, "/explore/code?q=x")
		ctx.Data["Keyword"] = "x"
		CodeSearchFacets(ctx, nil, &code_indexer.SearchReport{Partial: partial}, nil)
		if partial {
			assert.Equal(t, code_indexer.MaxSearchWindow, ctx.Data["CodeSearchCountsPartial"])
		} else {
			assert.NotContains(t, ctx.Data, "CodeSearchCountsPartial")
		}
	}
}
