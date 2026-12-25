// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package drawio

import (
	"strings"
	"testing"

	"forgejo.org/modules/markup"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func render(t *testing.T, standalone bool, input string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := markup.Render(&markup.RenderContext{Ctx: t.Context(), Type: "drawio", InStandalonePage: standalone}, strings.NewReader(input), &out)
	return out.String(), err
}

func TestRender(t *testing.T) {
	defer test.MockVariableValue(&setting.StaticURLPrefix, "/sub")()
	const xml = `<mxfile><diagram>"><script>alert(1)</script>&amp;</diagram></mxfile>`

	t.Run("NotStandalone", func(t *testing.T) {
		out, err := render(t, false, xml)
		require.Error(t, err)
		assert.NotContains(t, out, "<script")
	})

	t.Run("Standalone", func(t *testing.T) {
		out, err := render(t, true, xml)
		require.NoError(t, err)
		assert.Contains(t, out, `<div class="mxgraph" data-mxgraph="{&#34;lightbox&#34;:false,`)
		assert.Contains(t, out, `&#34;xml&#34;:&#34;&lt;mxfile&gt;&lt;diagram&gt;\&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;&amp;amp;&lt;/diagram&gt;&lt;/mxfile&gt;&#34;}`)
		assert.NotContains(t, out, "<script>alert")
		assert.Contains(t, out, "mxStencilRegistry.allowEval=false;")
		assert.Contains(t, out, `<script src="/sub/assets/vendor/drawio/viewer-static-32.0.2.min.js"></script>`)
	})

	t.Run("TooLarge", func(t *testing.T) {
		defer test.MockVariableValue(&setting.UI.MaxDisplayFileSize, int64(len(xml)-1))()
		out, err := render(t, true, xml)
		require.Error(t, err)
		assert.NotContains(t, out, "mxgraph")
	})
}

func TestExtensions(t *testing.T) {
	defer test.MockVariableValue(&setting.DrawioEnabled, true)()
	assert.Equal(t, []string{".drawio", ".drawio.xml"}, Renderer{}.Extensions())

	setting.DrawioEnabled = false
	assert.Empty(t, Renderer{}.Extensions())
}

func TestIsEmbeddable(t *testing.T) {
	defer test.MockVariableValue(&setting.DrawioEnabled, true)()
	defer test.MockVariableValue(&setting.AppURL, "https://example.com/sub/")()
	defer test.MockVariableValue(&setting.AppSubURL, "/sub")()

	for _, c := range []struct {
		base, dest string
		want       bool
	}{
		{"/sub/o/r", "/sub/o/r/media/branch/main/docs/a.drawio", true},
		{"/sub/o/r/", "/sub/o/r/src/tag/v1/a.DRAWIO", true},
		{"/sub/o/p/r", "/sub/o/p/r/raw/commit/abc/a.drawio.xml?x=1#y", true},
		{"https://example.com/sub/o/r/", "https://example.com/sub/o/r/media/branch/main/a.drawio", true},
		{"/sub/o/r", "https://example.com/sub/o/r/src/branch/main/a.drawio", true},
		// not a diagram, not this repository or not a file link
		{"/sub/o/r", "/sub/o/r/media/branch/main/a.drawio.svg", false},
		{"/sub/o/r", "/sub/o/r2/media/branch/main/a.drawio", false},
		{"/sub/o/r", "/sub/o/other/media/branch/main/a.drawio", false},
		{"/sub/o/r", "https://evil.example/sub/o/r/media/branch/main/a.drawio", false},
		{"/sub/o/r", "/sub/o/r/wiki/raw/a.drawio", false},
		{"/sub/o/r", "/sub/o/r/a.drawio", false},
		{"/sub/o/r", "/sub/o/r/media/blob/a.drawio", false},
		{"/sub/o/r", "/sub/o/r/src/branch/main/../../../x/y/src/branch/main/a.drawio", false},
		{"/sub/o/r", "/sub/o/r/media/branch/main%2F..%2F..%2F..%2Fx/a.drawio", false},
		{"/sub/o/r", "/sub/o/r/media/branch/main%5c..%5Cx/a.drawio", false},
		{"/sub/o/r", "/sub/o/r/media/branch/main\\x/a.drawio", false},
		{"", "/sub/o/r/media/branch/main/a.drawio", false},
	} {
		assert.Equal(t, c.want, IsEmbeddable(c.base, c.dest), "%s %s", c.base, c.dest)
	}

	setting.DrawioEnabled = false
	assert.False(t, IsEmbeddable("/sub/o/r", "/sub/o/r/media/branch/main/a.drawio"))
}
