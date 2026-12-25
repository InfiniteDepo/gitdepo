// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dot(a, b []float32) (s float32) {
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func TestFakeEmbeddingsAreNearForSharedWords(t *testing.T) {
	f := &Fake{}
	res, err := f.Embed(t.Context(), []string{"retry failed upload", "func retryFailedUpload()", "parse the config file"}, EmbedDocument)
	require.NoError(t, err)
	require.Len(t, res.Vectors, 3)
	for _, v := range res.Vectors {
		assert.Len(t, v, f.Dimensions())
		assert.InDelta(t, 1, dot(v, v), 1e-5)
	}
	assert.Greater(t, dot(res.Vectors[0], res.Vectors[1]), dot(res.Vectors[0], res.Vectors[2]))
	again, err := f.Embed(t.Context(), []string{"retry failed upload"}, EmbedQuery)
	require.NoError(t, err)
	assert.Equal(t, res.Vectors[0], again.Vectors[0])
	assert.Equal(t, []string{"retry", "failed", "upload"}, fakeWords("retryFailed_upload"))
}

func TestFakeChatRecordsAndStreams(t *testing.T) {
	f := &Fake{Answer: "see the webhook code"}
	var b strings.Builder
	res, err := f.Chat(t.Context(), &ChatRequest{
		System: "sys", Messages: []Message{{Role: RoleUser, Text: "where?"}},
		Documents: []Document{{ID: "1", Title: "a.go", Text: "marker"}},
	}, func(s string) error { b.WriteString(s); return nil })
	require.NoError(t, err)
	assert.Equal(t, "see the webhook code", b.String())
	assert.Positive(t, res.Usage.OutputTokens)
	assert.ElementsMatch(t, []string{"sys", "where?", "a.go", "marker"}, f.Sent())
}
