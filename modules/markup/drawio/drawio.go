// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package drawio

import (
	"encoding/json" //nolint:depguard // modules/json has no SetEscapeHTML
	"errors"
	"fmt"
	"html"
	"io"
	"path"
	"strings"

	"forgejo.org/modules/markup"
	"forgejo.org/modules/setting"
)

func init() {
	markup.RegisterRenderer(Renderer{})
}

// ViewerPath is the vendored draw.io viewer (jgraph/drawio v32.0.2, Apache-2.0).
const ViewerPath = "/assets/vendor/drawio/viewer-static-32.0.2.min.js"

// IsDiagram reports whether name is a draw.io diagram the viewer renders.
func IsDiagram(name string) bool {
	name = strings.ToLower(name)
	return setting.DrawioEnabled && (strings.HasSuffix(name, ".drawio") || strings.HasSuffix(name, ".drawio.xml"))
}

// IsEmbeddable reports whether dest is a file, media or raw link to a draw.io
// diagram of the repository at base. base and dest may be absolute URLs of this instance.
func IsEmbeddable(base, dest string) bool {
	toPath := func(s string) string {
		if rest, ok := strings.CutPrefix(s, setting.AppURL); ok {
			return setting.AppSubURL + "/" + rest
		}
		return s
	}
	dest, _, _ = strings.Cut(dest, "#")
	dest, _, _ = strings.Cut(dest, "?")
	base = strings.TrimSuffix(toPath(base), "/")
	rest, ok := strings.CutPrefix(toPath(dest), base+"/")
	lower := strings.ToLower(rest)
	if !ok || !strings.HasPrefix(base, "/") || !IsDiagram(rest) || path.Clean("/"+rest) != "/"+rest ||
		strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(rest, "\\") {
		return false
	}
	kind, rest, _ := strings.Cut(rest, "/")
	refType, rest, _ := strings.Cut(rest, "/")
	if (kind != "src" && kind != "media" && kind != "raw") ||
		(refType != "branch" && refType != "tag" && refType != "commit") || rest == "" {
		return false
	}
	return true
}

// Renderer implements markup.Renderer for draw.io diagrams. Its output only
// runs inside the sandboxed iframe served by the "/render" route.
type Renderer struct{}

// Name implements markup.Renderer
func (Renderer) Name() string {
	return "drawio"
}

// Extensions implements markup.Renderer
func (Renderer) Extensions() []string {
	if !setting.DrawioEnabled { // keep in step with IsDiagram
		return nil
	}
	return []string{".drawio", ".drawio.xml"}
}

// SanitizerRules implements markup.Renderer
func (Renderer) SanitizerRules() []setting.MarkupSanitizerRule {
	return nil
}

// SanitizerDisabled implements markup.ExternalRenderer
func (Renderer) SanitizerDisabled() bool {
	return true
}

// DisplayInIFrame implements markup.ExternalRenderer
func (Renderer) DisplayInIFrame() bool {
	return true
}

// Render implements markup.Renderer
func (Renderer) Render(ctx *markup.RenderContext, input io.Reader, output io.Writer) error {
	// The viewer must never run on Forgejo's origin, e.g. for a README.drawio rendered by type.
	if !ctx.InStandalonePage {
		return errors.New("drawio: can only be rendered in a standalone page")
	}

	data, err := io.ReadAll(io.LimitReader(input, setting.UI.MaxDisplayFileSize+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > setting.UI.MaxDisplayFileSize {
		return fmt.Errorf("drawio: file is larger than %d bytes", setting.UI.MaxDisplayFileSize)
	}

	var cfg strings.Builder
	enc := json.NewEncoder(&cfg)
	enc.SetEscapeHTML(false) // the attribute is HTML-escaped below
	if err := enc.Encode(map[string]any{
		"xml":      string(data),
		"toolbar":  "zoom layers pages",
		"nav":      true,
		"lightbox": false,
		"resize":   true,
	}); err != nil {
		return err
	}

	_, err = fmt.Fprintf(output, `<div class="mxgraph" data-mxgraph="%s"></div>
<script>window.onDrawioViewerLoad=()=>{mxStencilRegistry.allowEval=false;mxStencilRegistry.dynamicLoading=false;mxStyleRegistry.dynamicLoading=false;GraphViewer.processElements()}</script>
<script src="%s%s"></script>
`, html.EscapeString(cfg.String()), setting.StaticURLPrefix, ViewerPath)
	return err
}
