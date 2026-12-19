// Package site embeds the documentation site's pages so the server can search
// and serve them (core/docs) without the site being built or reachable.
package site

import (
	"embed"
	"io/fs"
)

//go:embed src/content/docs
var content embed.FS

// Docs is the docs site's content folder: paths such as guides/github-app.mdx.
// It holds only the .md and .mdx pages the site is built from.
var Docs fs.FS = mustSub(content, "src/content/docs")

func mustSub(f fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(f, dir)
	if err != nil {
		panic(err)
	}
	return sub
}
