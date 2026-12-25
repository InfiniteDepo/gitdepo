// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package markdown

import (
	"path"
	"strings"

	"forgejo.org/modules/markup"
	"forgejo.org/modules/markup/drawio"
	giteautil "forgejo.org/modules/util"

	"github.com/yuin/goldmark/ast"
)

func (g *ASTTransformer) transformImage(ctx *markup.RenderContext, v *ast.Image) {
	// Images need two things:
	//
	// 1. Their src needs to munged to be a real value
	// 2. If they're not wrapped with a link they need a link wrapper

	// Check if the destination is a real link
	if len(v.Destination) > 0 && !markup.IsLink(v.Destination) {
		dest := string(v.Destination)
		isRootRelative := strings.HasPrefix(dest, "/")
		dest = strings.TrimLeft(dest, "/")

		v.Destination = []byte(giteautil.URLJoin(
			ctx.Links.ResolveMediaLink(ctx.IsWiki, isRootRelative),
			dest,
		))
	}

	parent := v.Parent()
	// Create a link around image only if parent is not already a link
	if _, ok := parent.(*ast.Link); !ok && parent != nil {
		next := v.NextSibling()

		// A draw.io diagram of this repository becomes a link that the frontend shows in the
		// sandboxed iframe of the "/render" route (web_src/js/markup/drawio.js). The frontend
		// trusts neither the class nor the link: it embeds only diagrams of the page's repository.
		if drawio.IsEmbeddable(ctx.Links.Base, string(v.Destination)) && !ctx.IsWiki {
			link := ast.NewLink()
			link.Destination = v.Destination
			link.Title = v.Title
			link.SetAttributeString("class", []byte("drawio-embed"))
			for child := v.FirstChild(); child != nil; {
				next := child.NextSibling()
				link.AppendChild(link, child)
				child = next
			}
			if !link.HasChildren() {
				name, _, _ := strings.Cut(path.Base(string(v.Destination)), "?")
				link.AppendChild(link, ast.NewString([]byte(name)))
			}
			link.SetNextSibling(next)
			parent.ReplaceChild(parent, v, link)
			v.SetNextSibling(next)
			return
		}

		// Create a link wrapper
		wrap := ast.NewLink()
		wrap.Destination = v.Destination
		wrap.Title = v.Title
		wrap.SetAttributeString("target", []byte("_blank"))

		// Duplicate the current image node
		image := ast.NewImage(ast.NewLink())
		image.Destination = v.Destination
		image.Title = v.Title
		for _, attr := range v.Attributes() {
			image.SetAttribute(attr.Name, attr.Value)
		}
		image.SetAttributeString("loading", []byte("lazy"))
		for child := v.FirstChild(); child != nil; {
			next := child.NextSibling()
			image.AppendChild(image, child)
			child = next
		}

		// Append our duplicate image to the wrapper link
		wrap.AppendChild(wrap, image)

		// Wire in the next sibling
		wrap.SetNextSibling(next)

		// Replace the current node with the wrapper link
		parent.ReplaceChild(parent, v, wrap)

		// But most importantly ensure the next sibling is still on the old image too
		v.SetNextSibling(next)
	}
}
