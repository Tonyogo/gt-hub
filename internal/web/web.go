package web

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	minCompressBytes   = 1024
	maxCachedFileBytes = 4 * 1024 * 1024
	maxCacheEntries    = 64
)

var compressibleExts = map[string]string{
	".js":   "application/javascript; charset=utf-8",
	".mjs":  "application/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".html": "text/html; charset=utf-8",
	".htm":  "text/html; charset=utf-8",
	".svg":  "image/svg+xml",
	".json": "application/json; charset=utf-8",
	".txt":  "text/plain; charset=utf-8",
	".map":  "application/json; charset=utf-8",
	".xml":  "application/xml; charset=utf-8",
}

type gzipCacheEntry struct {
	key        string
	size       int64
	modTimeNs  int64
	compressed []byte
}

type gzipLRUCache struct {
	mu      sync.Mutex
	maxSize int
	ll      *list.List
	items   map[string]*list.Element
}

func newGzipLRUCache(maxSize int) *gzipLRUCache {
	return &gzipLRUCache{
		maxSize: maxSize,
		ll:      list.New(),
		items:   make(map[string]*list.Element, maxSize),
	}
}

func (c *gzipLRUCache) get(key string, size, modTimeNs int64) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*gzipCacheEntry)
	if entry.size != size || entry.modTimeNs != modTimeNs {
		c.ll.Remove(elem)
		delete(c.items, key)
		return nil, false
	}
	c.ll.MoveToFront(elem)
	return entry.compressed, true
}

func (c *gzipLRUCache) set(key string, size, modTimeNs int64, compressed []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		c.ll.MoveToFront(elem)
		elem.Value = &gzipCacheEntry{
			key:        key,
			size:       size,
			modTimeNs:  modTimeNs,
			compressed: compressed,
		}
		return
	}
	if c.ll.Len() >= c.maxSize {
		oldest := c.ll.Back()
		if oldest != nil {
			c.ll.Remove(oldest)
			delete(c.items, oldest.Value.(*gzipCacheEntry).key)
		}
	}
	elem := c.ll.PushFront(&gzipCacheEntry{
		key:        key,
		size:       size,
		modTimeNs:  modTimeNs,
		compressed: compressed,
	})
	c.items[key] = elem
}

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

func acceptsGzip(r *http.Request) bool {
	raw := strings.Join(r.Header.Values("Accept-Encoding"), ",")
	if raw == "" {
		return false
	}
	for _, part := range strings.Split(raw, ",") {
		segs := strings.Split(part, ";")
		tok := strings.TrimSpace(segs[0])
		if !strings.EqualFold(tok, "gzip") {
			continue
		}
		q := 1.0
		for _, rawParam := range segs[1:] {
			param := strings.TrimSpace(rawParam)
			eq := strings.IndexByte(param, '=')
			if eq <= 0 {
				continue
			}
			k := strings.TrimSpace(param[:eq])
			v := strings.TrimSpace(param[eq+1:])
			if strings.EqualFold(k, "q") {
				parsed, err := strconv.ParseFloat(v, 64)
				if err != nil {
					q = 0
				} else {
					q = parsed
				}
			}
		}
		if q <= 0 {
			return false
		}
		return true
	}
	return false
}

func buildWeakETag(size int64, modTime time.Time) string {
	return fmt.Sprintf(`W/"%x-%x-gzip"`, size, modTime.UnixMilli())
}

func matchesIfNoneMatch(headerVal, etag string) bool {
	if headerVal == "" {
		return false
	}
	if strings.TrimSpace(headerVal) == "*" {
		return true
	}
	for _, part := range strings.Split(headerVal, ",") {
		if strings.TrimSpace(part) == etag {
			return true
		}
	}
	return false
}

func tryServeCompressed(
	w http.ResponseWriter,
	r *http.Request,
	fsys fs.FS,
	relPath string,
	info fs.FileInfo,
	cacheControl string,
	cache *gzipLRUCache,
) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.Header.Get("Range") != "" {
		return false
	}
	ext := strings.ToLower(path.Ext(relPath))
	contentType, compressible := compressibleExts[ext]
	if !compressible || info.Size() < minCompressBytes {
		return false
	}
	if !acceptsGzip(r) {
		return false
	}

	etag := buildWeakETag(info.Size(), info.ModTime())

	if info.Size() > maxCachedFileBytes {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", cacheControl)
		w.Header().Set("Vary", "Accept-Encoding")
		w.Header().Set("ETag", etag)

		if matchesIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return true
		}

		f, err := fsys.Open(relPath)
		if err != nil {
			return false
		}
		defer f.Close()

		w.Header().Set("Content-Encoding", "gzip")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return true
		}
		w.WriteHeader(http.StatusOK)
		gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if err != nil {
			gz = gzip.NewWriter(w)
		}
		_, _ = io.Copy(gz, f)
		_ = gz.Close()
		return true
	}

	modNs := info.ModTime().UnixNano()
	compressed, ok := cache.get(relPath, info.Size(), modNs)
	if !ok {
		f, err := fsys.Open(relPath)
		if err != nil {
			return false
		}
		raw, readErr := io.ReadAll(f)
		_ = f.Close()
		if readErr != nil {
			return false
		}
		var buf bytes.Buffer
		gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err != nil {
			gz = gzip.NewWriter(&buf)
		}
		if _, err := gz.Write(raw); err != nil {
			_ = gz.Close()
			return false
		}
		if err := gz.Close(); err != nil {
			return false
		}
		if buf.Len() >= len(raw) {
			return false
		}
		compressed = buf.Bytes()
		cache.set(relPath, info.Size(), modNs, compressed)
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("Vary", "Accept-Encoding")
	w.Header().Set("ETag", etag)

	if matchesIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return true
	}

	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return true
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(compressed)
	return true
}

func serveFilePlain(w http.ResponseWriter, r *http.Request, fsys fs.FS, relPath string, cacheControl string) {
	f, err := fsys.Open(relPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", cacheControl)
	if ext := strings.ToLower(path.Ext(relPath)); ext != "" {
		if ct, ok := compressibleExts[ext]; ok {
			w.Header().Set("Content-Type", ct)
		}
	}
	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, path.Base(relPath), info.ModTime(), rs)
		return
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = io.Copy(w, f)
}

func NewHandler(fsys fs.FS, enabled bool) http.Handler {
	cache := newGzipLRUCache(maxCacheEntries)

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
			_, _ = w.Write([]byte("UI not built yet. Run bash scripts/build-go.sh."))
			return
		}

		reqPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if reqPath != "" && reqPath != "." {
			if f, err := fsys.Open(reqPath); err == nil {
				info, statErr := f.Stat()
				_ = f.Close()
				if statErr == nil && !info.IsDir() {
					cc := cacheControlForPath(reqPath)
					if tryServeCompressed(w, r, fsys, reqPath, info, cc, cache) {
						return
					}
					serveFilePlain(w, r, fsys, reqPath, cc)
					return
				}
			}
		}

		// SPA fallback to index.html
		idx, err := fsys.Open("index.html")
		if err != nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("UI not built yet. Run bash scripts/build-go.sh."))
			return
		}
		info, err := idx.Stat()
		_ = idx.Close()
		if err != nil || info.IsDir() {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("UI not built yet. Run bash scripts/build-go.sh."))
			return
		}
		if tryServeCompressed(w, r, fsys, "index.html", info, "no-cache", cache) {
			return
		}
		serveFilePlain(w, r, fsys, "index.html", "no-cache")
	})
}

func resolveDiskDistFS() fs.FS {
	candidates := []string{}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "dist", "frontend"),
			filepath.Join(exeDir, "..", "dist", "frontend"),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(wd, "dist", "frontend"),
			filepath.Join(wd, "internal", "web", "dist"),
		)
	}
	for _, dir := range candidates {
		if st, err := os.Stat(filepath.Join(dir, "index.html")); err == nil && !st.IsDir() {
			return os.DirFS(dir)
		}
	}
	return nil
}

func DefaultHandler(enabled bool) http.Handler {
	if !enabled {
		return NewHandler(nil, false)
	}
	fsys := DefaultFS()
	if fsys == nil {
		fsys = resolveDiskDistFS()
	}
	return NewHandler(fsys, enabled)
}
