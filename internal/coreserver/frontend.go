// SPDX-License-Identifier: MPL-2.0
package coreserver

import (
	"net/http"
	"path"
	"strings"
)

// frontendHandler serves the built frontend with explicit
// cache policy. The shell loads the page from a FIXED
// loopback origin (127.0.0.1:18765 since v0.73.46, so the
// first-screen cache and preferences survive restarts), and
// a bare http.FileServer sends no Cache-Control — WKWebView
// then applies heuristic caching to index.html and can keep
// serving the previous release's page (and its hashed
// assets) after an update: observed 2026-12-30, backend and
// shell on 0.73.54 while the page still ran the 0.73.47
// frontend. So: the entry document is never stored, hashed
// build assets (vite content-hash filenames under /assets/)
// are immutable, everything else (logo, fonts) revalidates.
func frontendHandler(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := path.Clean("/" + r.URL.Path)
		switch {
		case p == "/" || strings.HasSuffix(p, ".html"):
			w.Header().Set("Cache-Control", "no-store")
		case strings.HasPrefix(p, "/assets/"):
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		default:
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}
