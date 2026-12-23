package web

import (
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

func isReservedPath(p string) bool {
	return p == "/api" ||
		strings.HasPrefix(p, "/api/") ||
		p == "/health" ||
		p == "/install.sh" ||
		p == "/install.ps1" ||
		p == "/gt" ||
		strings.HasPrefix(p, "/gt/")
}

func cacheControlForPath(relPath string) string {
	clean := strings.TrimPrefix(path.Clean("/"+relPath), "/")
	base := strings.ToLower(path.Base(clean))
	if base == "index.html" || base == "favicon.svg" || base == "favicon.ico" || clean == "" || clean == "." {
		return "no-cache"
	}
	if strings.HasPrefix(clean, "assets/") {
		return "public, max-age=31536000, immutable"
	}
	return "public, max-age=3600"
}

func NewHandler(fsys fs.FS, enabled bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !enabled {
			http.NotFound(w, r)
			return
		}
		if isReservedPath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		if fsys == nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("UI not built yet. Run npm run build."))
			return
		}

		reqPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if reqPath != "" && reqPath != "." {
			if f, err := fsys.Open(reqPath); err == nil {
				info, statErr := f.Stat()
				_ = f.Close()
				if statErr == nil && !info.IsDir() {
					w.Header().Set("Cache-Control", cacheControlForPath(reqPath))
					http.FileServer(http.FS(fsys)).ServeHTTP(w, r)
					return
				}
			}
		}

		// SPA fallback to index.html
		idx, err := fsys.Open("index.html")
		if err != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("UI not built yet. Run npm run build."))
			return
		}
		defer idx.Close()
		info, err := idx.Stat()
		if err != nil || info.IsDir() {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("UI not built yet. Run npm run build."))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		if rs, ok := idx.(io.ReadSeeker); ok {
			http.ServeContent(w, r, "index.html", info.ModTime(), rs)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.Copy(w, idx)
	})
}

func DefaultHandler(enabled bool) http.Handler {
	return NewHandler(nil, enabled)
}
