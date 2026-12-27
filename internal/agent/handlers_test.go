package agent

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/Tonyogo/gt-hub/internal/security"
)

func runFileRPC(t *testing.T, control map[string]any, rawUpload []byte, opts FileRPCOptions) ([]map[string]any, [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var ctrls []map[string]any
	var bins [][]byte
	done := make(chan struct{}, 1)

	opts.SendControl = func(msg map[string]any, id string) {
		mu.Lock()
		ctrls = append(ctrls, msg)
		mu.Unlock()
		select {
		case done <- struct{}{}:
		default:
		}
	}
	opts.SendBinary = func(pkt []byte) {
		mu.Lock()
		bins = append(bins, append([]byte(nil), pkt...))
		mu.Unlock()
		select {
		case done <- struct{}{}:
		default:
		}
	}

	HandleFileRPC(control, rawUpload, opts)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for HandleFileRPC response for %v", control["action"])
	}
	mu.Lock()
	defer mu.Unlock()
	return ctrls, bins
}

func TestFileRPCSecurityBoundaries(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	opts := FileRPCOptions{
		DefaultPermissionMode: security.PermissionDefault,
		DefaultWorkspace:      ws,
	}

	// 1. Deny ~/.ssh/id_rsa
	ctrls, _ := runFileRPC(t, map[string]any{
		"reqId":  "r-ssh",
		"action": "read",
		"path":   filepath.Join(home, ".ssh", "id_rsa"),
	}, nil, opts)
	if ctrls[0]["success"] != false || !strings.Contains(ctrls[0]["error"].(string), "SecurityException") {
		t.Fatalf("expected ssh denial, got %+v", ctrls[0])
	}

	// 2. Deny rename whose newPath escapes workspace
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "r-ren",
		"action": "rename",
		"path":   filepath.Join(ws, "a.txt"),
		"params": map[string]any{"newPath": filepath.Join(outside, "escaped.txt")},
	}, nil, opts)
	if ctrls[0]["success"] != false || !strings.Contains(ctrls[0]["error"].(string), "SecurityException") {
		t.Fatalf("expected rename escape denial, got %+v", ctrls[0])
	}

	// 3. Deny mkdir whose dirName escapes workspace
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "r-mkdir",
		"action": "mkdir",
		"path":   ws,
		"params": map[string]any{"dirName": "../escape"},
	}, nil, opts)
	if ctrls[0]["success"] != false || !strings.Contains(ctrls[0]["error"].(string), "SecurityException") {
		t.Fatalf("expected mkdir escape denial, got %+v", ctrls[0])
	}

	// 4. Reject upload_chunk with "." or ".." or ""
	for _, badName := range []string{"", ".", ".."} {
		ctrls, _ = runFileRPC(t, map[string]any{
			"reqId":  "r-bad-up",
			"action": "upload_chunk",
			"path":   ws,
			"params": map[string]any{"filename": badName, "data": ""},
		}, nil, opts)
		if ctrls[0]["success"] != false {
			t.Fatalf("expected rejection for filename %q, got %+v", badName, ctrls[0])
		}
	}

	// 5. Bypass mode allows outside path
	bypassOpts := FileRPCOptions{
		DefaultPermissionMode: security.PermissionBypass,
		DefaultWorkspace:      ws,
	}
	extFile := filepath.Join(outside, "ok.txt")
	if err := os.WriteFile(extFile, []byte("bypass-ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "r-bypass",
		"action": "read",
		"path":   extFile,
	}, nil, bypassOpts)
	if ctrls[0]["success"] != true {
		t.Fatalf("expected bypass read success, got %+v", ctrls[0])
	}
}

func TestFileRPCAllOperationsAndChunking(t *testing.T) {
	ws := t.TempDir()
	opts := FileRPCOptions{
		DefaultPermissionMode: security.PermissionDefault,
		DefaultWorkspace:      ws,
		BinaryFile:            true,
	}

	// write
	ctrls, _ := runFileRPC(t, map[string]any{
		"reqId":  "w1",
		"action": "write",
		"path":   filepath.Join(ws, "hello.txt"),
		"params": map[string]any{"content": "hello world"},
	}, nil, opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("write failed: %+v", ctrls[0])
	}

	// mkdir
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "mk1",
		"action": "mkdir",
		"path":   ws,
		"params": map[string]any{"dirName": "sub"},
	}, nil, opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("mkdir failed: %+v", ctrls[0])
	}

	// list: dirs sorted before files
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "ls1",
		"action": "list",
		"path":   ws,
	}, nil, opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("list failed: %+v", ctrls[0])
	}
	listData := ctrls[0]["data"].(map[string]any)
	files := listData["files"].([]map[string]any)
	if len(files) != 2 || files[0]["name"] != "sub" || files[0]["isDirectory"] != true || files[1]["name"] != "hello.txt" || files[1]["extension"] != "txt" {
		t.Fatalf("unexpected list files: %+v", files)
	}
	if listData["separator"] != string(filepath.Separator) || listData["parentPath"] == nil {
		t.Fatalf("unexpected list metadata: %+v", listData)
	}

	// read text + gzip
	bigText := strings.Repeat("compressible-line\n", 400) // ~7.2 KB
	bigPath := filepath.Join(ws, "big.txt")
	if err := os.WriteFile(bigPath, []byte(bigText), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "rd-gz",
		"action": "read",
		"path":   bigPath,
		"params": map[string]any{"acceptEncoding": "gzip"},
	}, nil, opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("gzip read failed: %+v", ctrls[0])
	}
	rdData := ctrls[0]["data"].(map[string]any)
	if rdData["encoding"] != "gzip" || rdData["isBinary"] != false {
		t.Fatalf("expected gzip text response, got %+v", rdData)
	}
	rawGz, err := base64.StdEncoding.DecodeString(rdData["content"].(string))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(rawGz))
	if err != nil {
		t.Fatal(err)
	}
	unzipped, _ := io.ReadAll(zr)
	_ = zr.Close()
	if string(unzipped) != bigText {
		t.Fatalf("decompressed content mismatch")
	}

	// read binary detection (null byte in first 1024 bytes)
	binPath := filepath.Join(ws, "bin.dat")
	if err := os.WriteFile(binPath, []byte{0x01, 0x00, 0x02}, 0o600); err != nil {
		t.Fatal(err)
	}
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "rd-bin",
		"action": "read",
		"path":   binPath,
	}, nil, opts)
	if ctrls[0]["data"].(map[string]any)["isBinary"] != true {
		t.Fatalf("expected isBinary=true, got %+v", ctrls[0])
	}

	// read >5MB rejected
	over5MB := filepath.Join(ws, "over5.bin")
	if err := os.WriteFile(over5MB, make([]byte, 5*1024*1024+1), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "rd-over5",
		"action": "read",
		"path":   over5MB,
	}, nil, opts)
	if ctrls[0]["success"] != false || !strings.Contains(ctrls[0]["error"].(string), "5MB") {
		t.Fatalf("expected 5MB rejection, got %+v", ctrls[0])
	}

	// stat & rename & delete
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "st1",
		"action": "stat",
		"path":   filepath.Join(ws, "hello.txt"),
	}, nil, opts)
	if ctrls[0]["success"] != true || ctrls[0]["data"].(map[string]any)["isDirectory"] != false {
		t.Fatalf("stat failed: %+v", ctrls[0])
	}

	renamedPath := filepath.Join(ws, "sub", "moved.txt")
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "rn1",
		"action": "rename",
		"path":   filepath.Join(ws, "hello.txt"),
		"params": map[string]any{"newPath": renamedPath},
	}, nil, opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("rename failed: %+v", ctrls[0])
	}

	// upload_chunk offset=0 truncate then append at offset=5
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "up1",
		"action": "upload_chunk",
		"path":   ws,
		"params": map[string]any{"filename": "chunked.bin", "offset": 0, "truncate": true},
	}, []byte("HELLO"), opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("upload_chunk 1 failed: %+v", ctrls[0])
	}
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "up2",
		"action": "upload_chunk",
		"path":   ws,
		"params": map[string]any{"filename": "chunked.bin", "offset": 5, "isLast": true},
	}, []byte("-WORLD"), opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("upload_chunk 2 failed: %+v", ctrls[0])
	}
	gotChunked, err := os.ReadFile(filepath.Join(ws, "chunked.bin"))
	if err != nil || string(gotChunked) != "HELLO-WORLD" {
		t.Fatalf("chunked file = %q (%v), want HELLO-WORLD", string(gotChunked), err)
	}

	// download_chunk binary slice
	_, bins := runFileRPC(t, map[string]any{
		"reqId":  "dl-bin",
		"action": "download_chunk",
		"path":   filepath.Join(ws, "chunked.bin"),
		"params": map[string]any{"offset": 6, "length": 5},
	}, nil, opts)
	if len(bins) != 1 {
		t.Fatalf("expected 1 binary chunk response, got %d", len(bins))
	}
	pkt, ok := protocol.DecodeBinaryJSONBufferPacket(bins[0])
	if !ok || pkt.MsgType != protocol.MsgFileChunkRes || pkt.ID != "dl-bin" || string(pkt.RawData) != "WORLD" {
		t.Fatalf("unexpected binary download chunk: ok=%v pkt=%+v raw=%q", ok, pkt, string(pkt.RawData))
	}

	// download_chunk maxInlineBytes guard
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "dl-inline",
		"action": "download_chunk",
		"path":   filepath.Join(ws, "chunked.bin"),
		"params": map[string]any{"maxInlineBytes": 4},
	}, nil, opts)
	if ctrls[0]["success"] != true || ctrls[0]["data"].(map[string]any)["tooLargeForInline"] != true {
		t.Fatalf("expected tooLargeForInline, got %+v", ctrls[0])
	}

	// download_chunk >10MB direct limit
	over10MB := filepath.Join(ws, "over10.bin")
	if err := os.WriteFile(over10MB, make([]byte, 10*1024*1024+1), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "dl-over10",
		"action": "download_chunk",
		"path":   over10MB,
	}, nil, opts)
	if ctrls[0]["success"] != false || !strings.Contains(ctrls[0]["error"].(string), "10MB") {
		t.Fatalf("expected 10MB direct rejection, got %+v", ctrls[0])
	}

	// delete directory recursively
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "del-dir",
		"action": "delete",
		"path":   filepath.Join(ws, "sub"),
	}, nil, opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("delete dir failed: %+v", ctrls[0])
	}
	if _, err := os.Stat(filepath.Join(ws, "sub")); !os.IsNotExist(err) {
		t.Fatalf("expected sub dir to be deleted")
	}
}

func TestCmdExecHandler(t *testing.T) {
	tm := NewTaskManager("", false)
	defer tm.Shutdown()

	var mu sync.Mutex
	var msgs []map[string]any
	finishCh := make(chan map[string]any, 1)
	resCh := make(chan map[string]any, 8)

	send := func(msg map[string]any, id string) {
		mu.Lock()
		msgs = append(msgs, msg)
		mu.Unlock()
		switch msg["type"] {
		case "cmd_task_finished":
			finishCh <- msg
		case "cmd_exec_res":
			resCh <- msg
		}
	}

	sleepCmd, sleepEnv := testSleepCmd(false)
	printCmd, printEnv := testPrintCmd("exec-ok")

	// start
	HandleCmdExec(map[string]any{
		"reqId":   "c1",
		"action":  "start",
		"taskId":  "exec-1",
		"command": printCmd,
		"env":     printEnv,
	}, tm, send)
	r1 := <-resCh
	if r1["success"] != true {
		t.Fatalf("start failed: %+v", r1)
	}
	fin := <-finishCh
	if fin["taskId"] != "exec-1" || fin["status"] != "completed" || fin["output"] != "exec-ok" {
		t.Fatalf("unexpected finish: %+v", fin)
	}

	// poll
	HandleCmdExec(map[string]any{
		"reqId":  "c2",
		"action": "poll",
		"taskId": "exec-1",
		"offset": 5,
	}, tm, send)
	r2 := <-resCh
	if r2["success"] != true || r2["data"].(map[string]any)["output"] != "ok" {
		t.Fatalf("poll failed: %+v", r2)
	}

	// list
	HandleCmdExec(map[string]any{
		"reqId":  "c3",
		"action": "list",
		"limit":  10,
	}, tm, send)
	r3 := <-resCh
	if r3["success"] != true {
		t.Fatalf("list failed: %+v", r3)
	}

	// kill running task
	HandleCmdExec(map[string]any{
		"reqId":   "c4",
		"action":  "start",
		"taskId":  "exec-sleep",
		"command": sleepCmd,
		"env":     sleepEnv,
	}, tm, send)
	<-resCh
	time.Sleep(50 * time.Millisecond)
	HandleCmdExec(map[string]any{
		"reqId":  "c5",
		"action": "kill",
		"taskId": "exec-sleep",
		"signal": "SIGTERM",
	}, tm, send)
	r5 := <-resCh
	if r5["success"] != true || r5["data"].(map[string]any)["status"] != "killed" {
		t.Fatalf("kill failed: %+v", r5)
	}
	<-finishCh

	// unknown action
	HandleCmdExec(map[string]any{
		"reqId":  "c6",
		"action": "bogus",
	}, tm, send)
	r6 := <-resCh
	if r6["success"] != false {
		t.Fatalf("expected unknown action failure, got %+v", r6)
	}
}

func TestFileRPCIgnoresRemotePolicyOverrides(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	secretFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	untrustedOpts := FileRPCOptions{
		DefaultPermissionMode: security.PermissionDefault,
		DefaultWorkspace:      ws,
		TrustCallerPolicy:     false,
	}

	for _, target := range []string{secretFile, filepath.Join(home, ".ssh", "id_rsa")} {
		ctrls, _ := runFileRPC(t, map[string]any{
			"reqId":          "r-override",
			"action":         "read",
			"path":           target,
			"permissionMode": "bypass",
			"workspace":      "/",
		}, nil, untrustedOpts)
		if ctrls[0]["success"] != false || !strings.Contains(ctrls[0]["error"].(string), "SecurityException") {
			t.Fatalf("expected SecurityException for %s, got %+v", target, ctrls[0])
		}
	}

	trustedOpts := FileRPCOptions{
		TrustCallerPolicy: true,
	}
	ctrls, _ := runFileRPC(t, map[string]any{
		"reqId":          "r-trusted",
		"action":         "read",
		"path":           secretFile,
		"permissionMode": "bypass",
		"workspace":      "/",
	}, nil, trustedOpts)
	if ctrls[0]["success"] != true {
		t.Fatalf("expected trusted caller override to succeed, got %+v", ctrls[0])
	}
}

func TestFileRPCDownloadChunkOverflowSafe(t *testing.T) {
	ws := t.TempDir()
	fp := filepath.Join(ws, "data.bin")
	if err := os.WriteFile(fp, bytes.Repeat([]byte("A"), 200), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := FileRPCOptions{
		DefaultPermissionMode: security.PermissionDefault,
		DefaultWorkspace:      ws,
	}

	// (a) offset: 100, length: MaxInt64 -> 100 bytes
	ctrls, _ := runFileRPC(t, map[string]any{
		"reqId":  "dl-1",
		"action": "download_chunk",
		"path":   fp,
		"params": map[string]any{"offset": int64(100), "length": int64(math.MaxInt64)},
	}, nil, opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("expected success for (100, MaxInt64), got %+v", ctrls[0])
	}
	d1 := ctrls[0]["data"].(map[string]any)
	if d1["length"] != 100 {
		t.Fatalf("expected length 100, got %+v", d1)
	}

	// (b) offset: 200 (EOF), length: MaxInt64 -> 0 bytes
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "dl-2",
		"action": "download_chunk",
		"path":   fp,
		"params": map[string]any{"offset": int64(200), "length": int64(math.MaxInt64)},
	}, nil, opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("expected success for (200, MaxInt64), got %+v", ctrls[0])
	}
	d2 := ctrls[0]["data"].(map[string]any)
	if d2["length"] != 0 {
		t.Fatalf("expected length 0, got %+v", d2)
	}

	// (c) negatives rejected
	for _, tc := range []map[string]any{
		{"offset": int64(-1), "length": int64(10)},
		{"offset": int64(0), "length": int64(-5)},
	} {
		ctrls, _ = runFileRPC(t, map[string]any{
			"reqId":  "dl-neg",
			"action": "download_chunk",
			"path":   fp,
			"params": tc,
		}, nil, opts)
		if ctrls[0]["success"] != false || !strings.Contains(ctrls[0]["error"].(string), "Invalid offset or length") {
			t.Fatalf("expected Invalid offset or length for %+v, got %+v", tc, ctrls[0])
		}
	}
}

func TestFileHandleCacheInvalidationAndGzipUpload(t *testing.T) {
	ws := t.TempDir()
	opts := FileRPCOptions{
		DefaultPermissionMode: security.PermissionDefault,
		DefaultWorkspace:      ws,
		BinaryFile:            true,
	}

	// Upload compressible chunks using gzip content-encoding + file handle cache
	part1 := bytes.Repeat([]byte("AAAABBBBCCCCDDDD"), 512)
	part2 := bytes.Repeat([]byte("EEEEFFFFGGGGHHHH"), 512)
	gzCompress := func(in []byte) []byte {
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		_, _ = zw.Write(in)
		_ = zw.Close()
		return buf.Bytes()
	}

	ctrls, _ := runFileRPC(t, map[string]any{
		"reqId":  "gz-up-1",
		"action": "upload_chunk",
		"path":   ws,
		"params": map[string]any{
			"filename": "cached.log",
			"offset":   int64(0),
			"truncate": true,
			"encoding": "gzip",
		},
	}, gzCompress(part1), opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("gz upload chunk 1 failed: %+v", ctrls[0])
	}

	// Write handle should be cached while waiting for subsequent chunks
	target := filepath.Join(ws, "cached.log")
	if defaultFileHandleCache.Len() == 0 {
		t.Fatalf("expected write handle cached before isLast=true")
	}

	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "gz-up-2",
		"action": "upload_chunk",
		"path":   ws,
		"params": map[string]any{
			"filename": "cached.log",
			"offset":   int64(len(part1)),
			"isLast":   true,
			"encoding": "gzip",
		},
	}, gzCompress(part2), opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("gz upload chunk 2 failed: %+v", ctrls[0])
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile cached.log: %v", err)
	}
	want := append(append([]byte(nil), part1...), part2...)
	if !bytes.Equal(got, want) {
		t.Fatalf("uploaded content mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}

	// Sequential reads should keep handle cached; write/rename/delete must invalidate it
	_, bins := runFileRPC(t, map[string]any{
		"reqId":  "dl-cache-1",
		"action": "download_chunk",
		"path":   target,
		"params": map[string]any{"offset": int64(0), "length": int64(128)},
	}, nil, opts)
	if len(bins) != 1 {
		t.Fatalf("expected binary read chunk, got %d", len(bins))
	}

	key := fileHandleKey{path: filepath.Clean(target), writable: false}
	defaultFileHandleCache.mu.Lock()
	_, stillCached := defaultFileHandleCache.entries[key]
	defaultFileHandleCache.mu.Unlock()
	if !stillCached {
		t.Fatalf("expected read handle cached for %s", target)
	}

	// Rename must invalidate cached handle
	renamed := filepath.Join(ws, "renamed.log")
	ctrls, _ = runFileRPC(t, map[string]any{
		"reqId":  "rn-cache",
		"action": "rename",
		"path":   target,
		"params": map[string]any{"newPath": renamed},
	}, nil, opts)
	if ctrls[0]["success"] != true {
		t.Fatalf("rename failed: %+v", ctrls[0])
	}
	defaultFileHandleCache.mu.Lock()
	_, cachedAfterRename := defaultFileHandleCache.entries[key]
	defaultFileHandleCache.mu.Unlock()
	if cachedAfterRename {
		t.Fatalf("expected rename to invalidate read cache entry")
	}

	// Single-RPC Range header read
	_, rangeBins := runFileRPC(t, map[string]any{
		"reqId":  "dl-range",
		"action": "download_chunk",
		"path":   renamed,
		"params": map[string]any{"rangeHeader": "bytes=10-25", "maxChunkBytes": int64(1024)},
	}, nil, opts)
	if len(rangeBins) != 1 {
		t.Fatalf("expected 1 range binary response, got %d", len(rangeBins))
	}
	rpkt, ok := protocol.DecodeBinaryJSONBufferPacket(rangeBins[0])
	if !ok || string(rpkt.RawData) != string(want[10:26]) {
		t.Fatalf("range data mismatch: ok=%v got=%q want=%q", ok, string(rpkt.RawData), string(want[10:26]))
	}
}
