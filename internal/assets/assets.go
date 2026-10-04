// Package assets embeds the compiled + vendored static files served at
// /public/assets/ (dagobert.css/js, images, and third-party files under
// vendor/). See internal/frontend for the source inputs that build-web
// compiles into dagobert.css.
//
// Files in vendor/ are served as immutable, so any content change needs a new
// versioned name. Top-level files are referenced through URL, which adds a
// content hash so they can be served as immutable too.
package assets

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
)

//go:embed *.css *.js *.ico *.svg *.webp vendor
var FS embed.FS

var hashes = func() map[string]string {
	entries, err := fs.ReadDir(FS, ".")
	if err != nil {
		panic(err)
	}

	m := map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := fs.ReadFile(FS, e.Name())
		if err != nil {
			panic(err)
		}
		sum := sha256.Sum256(b)
		m[e.Name()] = hex.EncodeToString(sum[:4])
	}
	return m
}()

// Hash returns the content hash of the top-level file name, or "" if there is
// no such file.
func Hash(name string) string {
	return hashes[name]
}

// URL returns the path of the top-level file name with its content hash.
func URL(name string) string {
	return "/public/assets/" + name + "?v=" + hashes[name]
}
