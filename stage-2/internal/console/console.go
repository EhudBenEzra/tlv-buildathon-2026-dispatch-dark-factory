// Package console serves the page of the operations team. The page and its assets
// are built into the binary, and the page reads the day through the public API.
package console

import (
	"embed"
	"net/http"
	"strconv"
)

//go:embed assets
var assets embed.FS

type asset struct{ file, contentType string }

var routes = map[string]asset{
	"/console":             {"assets/index.html", "text/html; charset=utf-8"},
	"/console/console.css": {"assets/console.css", "text/css; charset=utf-8"},
	"/console/console.js":  {"assets/console.js", "text/javascript; charset=utf-8"},
}

// policy lets the page load only what this service serves.
const policy = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; " +
	"img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// Serve answers a read of one of the console's paths and reports whether path was
// one of them.
func Serve(w http.ResponseWriter, path string) bool {
	a, ok := routes[path]
	if !ok {
		return false
	}
	data, err := assets.ReadFile(a.file)
	if err != nil {
		// The files are part of the binary.
		panic("console: " + err.Error())
	}
	h := w.Header()
	h.Set("Content-Type", a.contentType)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	h.Set("Cache-Control", "no-cache")
	h.Set("Content-Security-Policy", policy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// A failed write means the client went away; there is nobody to tell.
	_, _ = w.Write(data)
	return true
}
