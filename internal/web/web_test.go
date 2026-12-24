package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestWebHandlerPlaceholderAndSPA(t *testing.T) {
	// 1. nil FS with enabled=true returns 404 build hint
	hNil := NewHandler(nil, true)
	rec := httptest.NewRecorder()
	hNil.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "UI not built yet. Run bash scripts/build-go.sh.") {
		t.Fatalf("nil FS got %d %q", rec.Code, rec.Body.String())
	}

	memFS := fstest.MapFS{
		"index.html":    {Data: []byte("<html><body>SPA</body></html>")},
		"assets/app.js": {Data: []byte("console.log('hi')")},
	}

	// 2. Static asset serves with immutable cache control
	hMem := NewHandler(memFS, true)
	recAsset := httptest.NewRecorder()
	hMem.ServeHTTP(recAsset, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if recAsset.Code != http.StatusOK {
		t.Fatalf("asset code = %d, want 200", recAsset.Code)
	}
	if cc := recAsset.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("asset Cache-Control = %q", cc)
	}

	// 3. SPA fallback serves index.html with no-cache
	recSPA := httptest.NewRecorder()
	hMem.ServeHTTP(recSPA, httptest.NewRequest(http.MethodGet, "/nodes/abc", nil))
	if recSPA.Code != http.StatusOK || !strings.Contains(recSPA.Body.String(), "SPA") {
		t.Fatalf("SPA fallback got %d %q", recSPA.Code, recSPA.Body.String())
	}
	if cc := recSPA.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("SPA Cache-Control = %q", cc)
	}

	// 4. Reserved paths are never rewritten to index.html
	for _, reserved := range []string{"/api/foo", "/api/health", "/health", "/install.sh", "/install.ps1", "/gt", "/gt/latest"} {
		recRes := httptest.NewRecorder()
		hMem.ServeHTTP(recRes, httptest.NewRequest(http.MethodGet, reserved, nil))
		if recRes.Code != http.StatusNotFound || strings.Contains(recRes.Body.String(), "SPA") {
			t.Fatalf("reserved %s got %d %q", reserved, recRes.Code, recRes.Body.String())
		}
	}

	// 5. enabled=false and DefaultHandler(false) return 404 without serving index.html
	hDis := NewHandler(memFS, false)
	recDis := httptest.NewRecorder()
	hDis.ServeHTTP(recDis, httptest.NewRequest(http.MethodGet, "/", nil))
	if recDis.Code != http.StatusNotFound || strings.Contains(recDis.Body.String(), "SPA") {
		t.Fatalf("disabled UI got %d %q", recDis.Code, recDis.Body.String())
	}

	recDefDis := httptest.NewRecorder()
	DefaultHandler(false).ServeHTTP(recDefDis, httptest.NewRequest(http.MethodGet, "/", nil))
	if recDefDis.Code != http.StatusNotFound {
		t.Fatalf("DefaultHandler(false) got %d, want 404", recDefDis.Code)
	}
}

func TestWebHandlerGzipCacheETagAndRange(t *testing.T) {
	largeJS := bytes.Repeat([]byte("console.log('hello gt-hub static middleware');\n"), 60) // ~2.8 KiB
	smallJS := []byte("console.log('tiny');")                                             // < 1 KiB
	modTime := time.Unix(1700000000, 0).UTC()

	memFS := fstest.MapFS{
		"index.html":      {Data: []byte("<html><body>" + strings.Repeat("<span>SPA</span>", 100) + "</body></html>"), ModTime: modTime},
		"assets/large.js": {Data: largeJS, ModTime: modTime},
		"assets/small.js": {Data: smallJS, ModTime: modTime},
		"favicon.svg":     {Data: []byte("<svg></svg>"), ModTime: modTime},
	}

	h := NewHandler(memFS, true)

	// 1. Compressible asset >= 1 KiB with Accept-Encoding: gzip
	req := httptest.NewRequest(http.MethodGet, "/assets/large.js", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("gzip get status = %d, want 200", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", ce)
	}
	if vary := rec.Header().Get("Vary"); vary != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want Accept-Encoding", vary)
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("ETag = %q, want weak ETag", etag)
	}

	gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	decompressed, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if !bytes.Equal(decompressed, largeJS) {
		t.Fatalf("decompressed content mismatch (got %d bytes, want %d bytes)", len(decompressed), len(largeJS))
	}

	// 2. If-None-Match returns 304 Not Modified
	req304 := httptest.NewRequest(http.MethodGet, "/assets/large.js", nil)
	req304.Header.Set("Accept-Encoding", "gzip")
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", rec304.Code)
	}
	if rec304.Body.Len() != 0 {
		t.Fatalf("304 body len = %d, want 0", rec304.Body.Len())
	}

	// 3. Range request bypasses compression
	reqRange := httptest.NewRequest(http.MethodGet, "/assets/large.js", nil)
	reqRange.Header.Set("Accept-Encoding", "gzip")
	reqRange.Header.Set("Range", "bytes=0-10")
	recRange := httptest.NewRecorder()
	h.ServeHTTP(recRange, reqRange)
	if recRange.Code != http.StatusPartialContent {
		t.Fatalf("Range status = %d, want 206", recRange.Code)
	}
	if ce := recRange.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("Range Content-Encoding = %q, want empty", ce)
	}
	if !bytes.Equal(recRange.Body.Bytes(), largeJS[:11]) {
		t.Fatalf("Range body = %q, want %q", recRange.Body.Bytes(), largeJS[:11])
	}

	// 4. Files under 1 KiB bypass gzip compression
	reqSmall := httptest.NewRequest(http.MethodGet, "/assets/small.js", nil)
	reqSmall.Header.Set("Accept-Encoding", "gzip")
	recSmall := httptest.NewRecorder()
	h.ServeHTTP(recSmall, reqSmall)
	if recSmall.Code != http.StatusOK {
		t.Fatalf("small status = %d, want 200", recSmall.Code)
	}
	if ce := recSmall.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("small file Content-Encoding = %q, want empty", ce)
	}

	// 5. HEAD with Accept-Encoding: gzip returns Content-Encoding: gzip and empty body
	reqHead := httptest.NewRequest(http.MethodHead, "/assets/large.js", nil)
	reqHead.Header.Set("Accept-Encoding", "gzip")
	recHead := httptest.NewRecorder()
	h.ServeHTTP(recHead, reqHead)
	if recHead.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", recHead.Code)
	}
	if ce := recHead.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("HEAD Content-Encoding = %q, want gzip", ce)
	}
	if recHead.Body.Len() != 0 {
		t.Fatalf("HEAD body len = %d, want 0", recHead.Body.Len())
	}

	// 6. Favicon keeps no-cache
	recFav := httptest.NewRecorder()
	h.ServeHTTP(recFav, httptest.NewRequest(http.MethodGet, "/favicon.svg", nil))
	if cc := recFav.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("favicon Cache-Control = %q, want no-cache", cc)
	}

	// 7. Streaming gzip for > 4 MiB files
	hugeJS := bytes.Repeat([]byte("export const x = 'gt-hub-streaming-gzip';\n"), 110000) // ~4.6 MiB
	memFS["assets/huge.js"] = &fstest.MapFile{Data: hugeJS, ModTime: modTime}
	reqHuge := httptest.NewRequest(http.MethodGet, "/assets/huge.js", nil)
	reqHuge.Header.Set("Accept-Encoding", "gzip")
	recHuge := httptest.NewRecorder()
	h.ServeHTTP(recHuge, reqHuge)
	if recHuge.Code != http.StatusOK || recHuge.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("huge gzip got code=%d enc=%q", recHuge.Code, recHuge.Header().Get("Content-Encoding"))
	}
	grHuge, err := gzip.NewReader(bytes.NewReader(recHuge.Body.Bytes()))
	if err != nil {
		t.Fatalf("huge gzip.NewReader: %v", err)
	}
	hugeOut, err := io.ReadAll(grHuge)
	_ = grHuge.Close()
	if err != nil || !bytes.Equal(hugeOut, hugeJS) {
		t.Fatalf("huge decompressed mismatch: err=%v len=%d/%d", err, len(hugeOut), len(hugeJS))
	}
}

func TestAcceptsGzipQValues(t *testing.T) {
	cases := []struct {
		hdr  string
		want bool
	}{
		{"gzip;q=0", false},
		{"gzip;q=0.0000", false},
		{"gzip;q=0;level=1", false},
		{"gzip;foo=bar;q=0", false},
		{"gzip;q=0.5", true},
		{"gzip;level=1;q=1", true},
		{"br, gzip", true},
		{"br", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Accept-Encoding", tc.hdr)
		if got := acceptsGzip(req); got != tc.want {
			t.Fatalf("Accept-Encoding=%q got %v, want %v", tc.hdr, got, tc.want)
		}
	}
}
