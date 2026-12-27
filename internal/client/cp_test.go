package client

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCpParseArgs(t *testing.T) {
	// local -> remote
	src, dest, err := ParseCpArgs([]string{"/tmp/a.txt", "node-1:/tmp/b.txt"})
	if err != nil {
		t.Fatalf("ParseCpArgs local->remote: %v", err)
	}
	if src.IsRemote || src.Path != "/tmp/a.txt" || !dest.IsRemote || dest.Host != "node-1" || dest.Path != "/tmp/b.txt" {
		t.Fatalf("unexpected specs: src=%+v dest=%+v", src, dest)
	}

	// remote -> local
	src, dest, err = ParseCpArgs([]string{"node-1:/var/log/a.log", "./a.log"})
	if err != nil {
		t.Fatalf("ParseCpArgs remote->local: %v", err)
	}
	if !src.IsRemote || src.Host != "node-1" || dest.IsRemote || dest.Path != "./a.log" {
		t.Fatalf("unexpected specs: src=%+v dest=%+v", src, dest)
	}

	// Windows drive path -> remote
	src, dest, err = ParseCpArgs([]string{`C:\data\file.bin`, "node-1:/tmp/file.bin"})
	if err != nil {
		t.Fatalf("ParseCpArgs windows drive: %v", err)
	}
	if src.IsRemote || src.Path != `C:\data\file.bin` || !dest.IsRemote || dest.Host != "node-1" {
		t.Fatalf("unexpected windows specs: src=%+v dest=%+v", src, dest)
	}

	// Missing args
	if _, _, err := ParseCpArgs([]string{"onlyone"}); err == nil {
		t.Fatal("expected error for <2 args")
	}
	// Two local args
	if _, _, err := ParseCpArgs([]string{"/a", "/b"}); err == nil {
		t.Fatal("expected error for local->local")
	}
	// Two remote args
	if _, _, err := ParseCpArgs([]string{"n1:/a", "n2:/b"}); err == nil {
		t.Fatal("expected error for remote->remote")
	}
}

func TestCpUploadLocalFile(t *testing.T) {
	tmpDir := t.TempDir()
	filename := `bad"name.txt`
	if runtime.GOOS == "windows" {
		filename = `bad_name.txt`
	}
	localFile := filepath.Join(tmpDir, filename)
	payload := bytes.Repeat([]byte("hello-gt-cp-"), 200)
	if err := os.WriteFile(localFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	var gotKey, gotHost, gotPath, gotFilename string
	var gotBytes []byte
	var gotContentLength int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/files/upload" {
			http.NotFound(w, r)
			return
		}
		gotKey = r.Header.Get("x-admin-key")
		gotHost = r.URL.Query().Get("hostId")
		gotPath = r.URL.Query().Get("path")
		gotContentLength = r.ContentLength

		mr, err := r.MultipartReader()
		if err != nil {
			t.Fatalf("MultipartReader: %v", err)
		}
		part, err := mr.NextPart()
		if err != nil {
			t.Fatalf("NextPart: %v", err)
		}
		if part.FormName() != "file" {
			t.Fatalf("expected form field 'file', got %q", part.FormName())
		}
		gotFilename = part.FileName()
		gotBytes, err = io.ReadAll(part)
		if err != nil {
			t.Fatalf("ReadAll part: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
	}))
	defer srv.Close()

	env, out, _ := newTestClientEnv(t, srv.URL, "secret-key")
	if err := UploadLocalFile(context.Background(), env, "h1", localFile, "/remote/dir"); err != nil {
		t.Fatalf("UploadLocalFile: %v", err)
	}
	if gotKey != "secret-key" || gotHost != "h1" || gotPath != "/remote/dir" {
		t.Fatalf("unexpected metadata: key=%q host=%q path=%q", gotKey, gotHost, gotPath)
	}
	if gotContentLength <= 0 {
		t.Fatalf("expected positive Content-Length, got %d", gotContentLength)
	}
	if strings.ContainsAny(gotFilename, "\"\r\n") {
		t.Fatalf("filename not sanitized: %q", gotFilename)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("uploaded payload mismatch: got %d bytes, want %d", len(gotBytes), len(payload))
	}
	if !strings.Contains(out.String(), "Successfully copied") {
		t.Fatalf("unexpected stdout: %q", out.String())
	}

	// Missing file and directory upload rejected
	if err := UploadLocalFile(context.Background(), env, "h1", filepath.Join(tmpDir, "missing"), "."); err == nil {
		t.Fatal("expected error for missing file")
	}
	if err := UploadLocalFile(context.Background(), env, "h1", tmpDir, "."); err == nil {
		t.Fatal("expected error for directory upload")
	}
}

func TestCpDownloadRemoteFile(t *testing.T) {
	origBackoff := cpRetryBackoffFn
	cpRetryBackoffFn = func(attempt int) time.Duration { return 5 * time.Millisecond }
	defer func() { cpRetryBackoffFn = origBackoff }()

	fullData := []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ")

	// 1. Normal full download via .part file + target directory resolution
	t.Run("full and dir target", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(fullData)))
			_, _ = w.Write(fullData)
		}))
		defer srv.Close()

		env, out, _ := newTestClientEnv(t, srv.URL, "k")
		dir := t.TempDir()
		if err := DownloadRemoteFile(context.Background(), env, "h1", "/remote/archive.tar.gz", dir); err != nil {
			t.Fatalf("DownloadRemoteFile dir: %v", err)
		}
		dest := filepath.Join(dir, "archive.tar.gz")
		got, err := os.ReadFile(dest)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !bytes.Equal(got, fullData) {
			t.Fatalf("downloaded = %q, want %q", got, fullData)
		}
		if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
			t.Fatalf(".part file must be removed after rename")
		}
		if !strings.Contains(out.String(), "Successfully copied") {
			t.Fatalf("unexpected stdout: %q", out.String())
		}
	})

	// 2. Resume from existing .part via Range -> HTTP 206
	t.Run("resume 206", func(t *testing.T) {
		var gotRange string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotRange = r.Header.Get("Range")
			w.Header().Set("Content-Range", "bytes 10-35/36")
			w.Header().Set("Content-Length", strconv.Itoa(len(fullData[10:])))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(fullData[10:])
		}))
		defer srv.Close()

		env, out, _ := newTestClientEnv(t, srv.URL, "k")
		dest := filepath.Join(t.TempDir(), "resumed.bin")
		if err := os.WriteFile(dest+".part", fullData[:10], 0o600); err != nil {
			t.Fatal(err)
		}
		if err := DownloadRemoteFile(context.Background(), env, "h1", "/remote/resumed.bin", dest); err != nil {
			t.Fatalf("DownloadRemoteFile resume: %v", err)
		}
		if gotRange != "bytes=10-" {
			t.Fatalf("Range header = %q, want bytes=10-", gotRange)
		}
		got, _ := os.ReadFile(dest)
		if !bytes.Equal(got, fullData) {
			t.Fatalf("resumed data = %q, want %q", got, fullData)
		}
		if !strings.Contains(out.String(), "[resumed]") {
			t.Fatalf("expected [resumed] tag, got %q", out.String())
		}
	})

	// 3. HTTP 416 deletes .part and restarts cleanly without Range
	t.Run("416 reset", func(t *testing.T) {
		var attempts int
		var secondRange string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts == 1 {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			secondRange = r.Header.Get("Range")
			w.Header().Set("Content-Length", strconv.Itoa(len(fullData)))
			_, _ = w.Write(fullData)
		}))
		defer srv.Close()

		env, _, _ := newTestClientEnv(t, srv.URL, "k")
		dest := filepath.Join(t.TempDir(), "reset.bin")
		if err := os.WriteFile(dest+".part", []byte("corrupt-extra-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := DownloadRemoteFile(context.Background(), env, "h1", "/remote/reset.bin", dest); err != nil {
			t.Fatalf("DownloadRemoteFile 416: %v", err)
		}
		if attempts != 2 || secondRange != "" {
			t.Fatalf("attempts=%d secondRange=%q", attempts, secondRange)
		}
		got, _ := os.ReadFile(dest)
		if !bytes.Equal(got, fullData) {
			t.Fatalf("reset data mismatch: %q", got)
		}
	})

	// 4. Transient HTTP 503 retries and succeeds
	t.Run("503 retry", func(t *testing.T) {
		var attempts int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			if attempts <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"busy"}`))
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(fullData)))
			_, _ = w.Write(fullData)
		}))
		defer srv.Close()

		env, _, _ := newTestClientEnv(t, srv.URL, "k")
		dest := filepath.Join(t.TempDir(), "retry.bin")
		if err := DownloadRemoteFile(context.Background(), env, "h1", "/remote/retry.bin", dest); err != nil {
			t.Fatalf("DownloadRemoteFile 503: %v", err)
		}
		if attempts != 3 {
			t.Fatalf("attempts = %d, want 3", attempts)
		}
		got, _ := os.ReadFile(dest)
		if !bytes.Equal(got, fullData) {
			t.Fatalf("retry data mismatch: %q", got)
		}
	})
}

func TestRunCpEndToEnd(t *testing.T) {
	var uploaded []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/terminal/hosts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hosts": []map[string]any{{"id": "h1", "name": "node-1", "status": "online"}},
			})
		case "/api/terminal/files/upload":
			mr, _ := r.MultipartReader()
			part, _ := mr.NextPart()
			uploaded, _ = io.ReadAll(part)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmpFile := filepath.Join(t.TempDir(), "hello.txt")
	if err := os.WriteFile(tmpFile, []byte("abc123"), 0o600); err != nil {
		t.Fatal(err)
	}
	env, _, _ := newTestClientEnv(t, srv.URL, "k")
	if err := RunCp(context.Background(), env, []string{tmpFile, "node-1:/tmp/hello.txt"}); err != nil {
		t.Fatalf("RunCp: %v", err)
	}
	if string(uploaded) != "abc123" {
		t.Fatalf("uploaded = %q, want abc123", uploaded)
	}
}

func TestCpDownloadWithGzipAndResumeRange(t *testing.T) {
	payload := bytes.Repeat([]byte("compressible-cp-payload-0123456789\n"), 300)

	t.Run("full download requests compress=1 and decodes gzip via X-Uncompressed-Length", func(t *testing.T) {
		var gotCompress, gotAcceptEnc string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotCompress = r.URL.Query().Get("compress")
			gotAcceptEnc = r.Header.Get("Accept-Encoding")
			var buf bytes.Buffer
			zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
			_, _ = zw.Write(payload)
			_ = zw.Close()
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("X-Uncompressed-Length", strconv.Itoa(len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
			_, _ = w.Write(buf.Bytes())
		}))
		defer srv.Close()

		// Use custom Transport with DisableCompression so Go HTTP client does not strip Content-Encoding transparently
		// if we want to inspect header handling, or verify standard transport + header both work.
		env, _, _ := newTestClientEnv(t, srv.URL, "k")
		env.HTTPClient = &http.Client{Transport: &http.Transport{DisableCompression: true}}
		dest := filepath.Join(t.TempDir(), "gz.log")
		if err := DownloadRemoteFile(context.Background(), env, "h1", "/remote/gz.log", dest); err != nil {
			t.Fatalf("DownloadRemoteFile gzip: %v", err)
		}
		if gotCompress != "1" || !strings.Contains(gotAcceptEnc, "gzip") {
			t.Fatalf("expected compress=1 & Accept-Encoding=gzip, got compress=%q enc=%q", gotCompress, gotAcceptEnc)
		}
		got, err := os.ReadFile(dest)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("decoded gzip content mismatch: err=%v len=%d want=%d", err, len(got), len(payload))
		}
	})

	t.Run("resume forces Range and Accept-Encoding identity", func(t *testing.T) {
		var gotRange, gotCompress, gotAcceptEnc string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotRange = r.Header.Get("Range")
			gotCompress = r.URL.Query().Get("compress")
			gotAcceptEnc = r.Header.Get("Accept-Encoding")
			w.Header().Set("Content-Range", "bytes 100-"+strconv.Itoa(len(payload)-1)+"/"+strconv.Itoa(len(payload)))
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)-100))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[100:])
		}))
		defer srv.Close()

		env, _, _ := newTestClientEnv(t, srv.URL, "k")
		dest := filepath.Join(t.TempDir(), "resume.log")
		if err := os.WriteFile(dest+".part", payload[:100], 0o600); err != nil {
			t.Fatal(err)
		}
		if err := DownloadRemoteFile(context.Background(), env, "h1", "/remote/resume.log", dest); err != nil {
			t.Fatalf("DownloadRemoteFile resume: %v", err)
		}
		if gotRange != "bytes=100-" || gotCompress != "" || gotAcceptEnc != "identity" {
			t.Fatalf("unexpected resume request headers: range=%q compress=%q enc=%q", gotRange, gotCompress, gotAcceptEnc)
		}
		got, err := os.ReadFile(dest)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("resumed content mismatch: err=%v len=%d want=%d", err, len(got), len(payload))
		}
	})
}
