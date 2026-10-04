// Package assets embeds the compiled + vendored static files served at
// /public/assets/ (dagobert.css/js, images, and third-party files under
// vendor/). See internal/frontend for the source inputs that build-web
// compiles into dagobert.css.
//
// Files in vendor/ are served as immutable, so any content change needs a new
// versioned name.
package assets

import "embed"

//go:embed *.css *.js *.ico *.svg *.webp vendor
var FS embed.FS
