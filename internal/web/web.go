// Package web serves the page of RigPool. Everything it needs is part of the
// program, nothing comes from the internet.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"

	"github.com/GotUrBack-Public/RigPool/internal/markdown"
)

//go:embed static
var embedded embed.FS

const policy = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; " +
	"img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// Handler serves the page and its files, and leaves everything else to next.
func Handler(next http.Handler) http.Handler {
	files, err := fs.Sub(embedded, "static")
	if err != nil {
		panic(err)
	}
	server := http.FileServerFS(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" {
			name = "index.html"
		}
		info, err := fs.Stat(files, name)
		colours := name == "highlight.css"
		if r.Method != http.MethodGet && r.Method != http.MethodHead || !colours && (err != nil || info.IsDir()) {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", policy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-cache") // a new RigPool brings a new page
		if colours {
			h.Set("Content-Type", "text/css; charset=utf-8")
			w.Write([]byte(markdown.CSS()))
			return
		}
		server.ServeHTTP(w, r)
	})
}
