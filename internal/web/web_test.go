package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestWebHandlerPlaceholderAndSPA(t *testing.T) {
	// 1. nil FS with enabled=true returns 404 build hint
	hNil := NewHandler(nil, true)
	rec := httptest.NewRecorder()
	hNil.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "UI not built yet. Run npm run build.") {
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

	// 4. Reserved path /api/health returns 404 and is not rewritten to index.html
	recAPI := httptest.NewRecorder()
	hMem.ServeHTTP(recAPI, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if recAPI.Code != http.StatusNotFound || strings.Contains(recAPI.Body.String(), "SPA") {
		t.Fatalf("reserved /api/health got %d %q", recAPI.Code, recAPI.Body.String())
	}

	// 5. enabled=false returns 404 without serving index.html
	hDis := NewHandler(memFS, false)
	recDis := httptest.NewRecorder()
	hDis.ServeHTTP(recDis, httptest.NewRequest(http.MethodGet, "/", nil))
	if recDis.Code != http.StatusNotFound || strings.Contains(recDis.Body.String(), "SPA") {
		t.Fatalf("disabled UI got %d %q", recDis.Code, recDis.Body.String())
	}
}
