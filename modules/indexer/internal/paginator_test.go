// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package internal

import (
	"math"
	"testing"

	"forgejo.org/models/db"
	"forgejo.org/modules/setting"

	"github.com/stretchr/testify/assert"
)

func TestParsePaginator(t *testing.T) {
	for _, c := range []struct {
		p           *db.ListOptions
		max         []int
		skip, limit int
	}{
		{nil, nil, 0, math.MaxInt32},
		{nil, []int{10000}, 0, 10000},
		{&db.ListOptions{PageSize: 0}, nil, 0, 0},
		{&db.ListOptions{Page: 3, PageSize: 20}, nil, 40, 20},
		{&db.ListOptions{Page: 0, PageSize: 20}, nil, 0, 20},
		// a page larger than the API's MaxResponseItems is kept, within the engine's limit
		{&db.ListOptions{Page: 1, PageSize: setting.API.MaxResponseItems + 1}, nil, 0, setting.API.MaxResponseItems + 1},
		{&db.ListOptions{Page: 1, PageSize: 20000}, []int{10000}, 0, 10000},
		{&db.ListOptions{Page: math.MaxInt, PageSize: 20}, nil, math.MaxInt / 2, 20},
		{&db.ListOptions{Page: 2, PageSize: -1}, nil, setting.API.DefaultPagingNum, setting.API.DefaultPagingNum},
	} {
		skip, limit := ParsePaginator(c.p, c.max...)
		assert.Equal(t, c.skip, skip, "%+v", c.p)
		assert.Equal(t, c.limit, limit, "%+v", c.p)
	}
}
