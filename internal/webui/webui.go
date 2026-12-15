// Package webui serves forgerun's web app: the React build from web/,
// embedded into the binary when built with -tags webui (see Makefile).
// Without the tag it serves a placeholder, so the backend builds and runs
// without Node.
package webui

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// Files returns the built app, or nil when this binary was built without it.
func Files() fs.FS { return files }

// Handler serves the app in fsys at /. Known app routes (/threads/t-…,
// /tasks/new, /settings) get index.html with 200 so a browser reload works;
// unknown paths get a real 404 (not a soft 404). A nil fsys serves a page
// explaining how to build the UI.
func Handler(fsys fs.FS) http.Handler {
	return handler(fsys)
}

func handler(fsys fs.FS) http.Handler {
	if fsys == nil {
		return http.HandlerFunc(placeholder)
	}
	files := http.FileServerFS(fsys)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		setSecurityHeaders(w)
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		switch name {
		case "index.html":
			name = "" // the app shell
		}
		if name != "" && exists(fsys, name) {
			// Vite puts a content hash in asset names, so they never change.
			if strings.HasPrefix(name, "assets/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			files.ServeHTTP(w, r)
			return
		}
		// Missing static assets and unknown discovery paths must be real 404s,
		// never a 200 HTML shell (which creates soft 404s and breaks ARD/Well-Known checks).
		if strings.HasPrefix(name, "assets/") || !isAppRoute(name) {
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Robots-Tag", "noindex")
			serveIndex(w, fsys, http.StatusNotFound)
			return
		}
		w.Header().Set("Cache-Control", "no-cache") // always pick up a new build
		serveIndex(w, fsys, http.StatusOK)
	})
}

// serveIndex sends the app shell.
func serveIndex(w http.ResponseWriter, fsys fs.FS, status int) {
	index, err := fs.ReadFile(fsys, "index.html")
	if err != nil {
		http.Error(w, "index.html is missing from the build", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(index)
}

// isAppRoute reports whether clean relative path name is a valid client-side
// route in the React router (/, /tasks/new, /threads/:id, /settings).
func isAppRoute(name string) bool {
	if name == "" || name == "tasks/new" || name == "settings" {
		return true
	}
	if rest, ok := strings.CutPrefix(name, "threads/"); ok && rest != "" && !strings.Contains(rest, "/") {
		return true
	}
	return false
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
}

func exists(fsys fs.FS, name string) bool {
	info, err := fs.Stat(fsys, name)
	return err == nil && !info.IsDir()
}

func placeholder(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!doctype html><meta charset="utf-8"><title>forgerun</title>
<body style="font-family:monospace;background:#0F1110;color:#ECEEEC;padding:40px;line-height:1.6">
<h1 style="font-weight:500">forgerun</h1>
<p>The API is running at <a style="color:#4ADE9B" href="/api/status">/api/status</a>, but this binary was built without the web UI.</p>
<p>Build it in: <code>make build</code> &nbsp;·&nbsp; or develop it live: <code>cd web &amp;&amp; npm run dev</code></p>
</body>`))
}
