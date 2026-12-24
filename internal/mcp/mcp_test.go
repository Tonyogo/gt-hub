package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tonyogo/gt-hub/internal/version"
)

type fakeAdapter struct {
	hosts      []HostEntry
	lastExec   map[string]any
	readResult map[string]any
}

func (f *fakeAdapter) ListNodes(ctx context.Context) ([]HostEntry, error) {
	return f.hosts, nil
}
func (f *fakeAdapter) StartExec(ctx context.Context, hostID string, opts ExecOptions) (map[string]any, error) {
	var waitVal any
	if opts.WaitMs != nil {
		waitVal = *opts.WaitMs
	}
	f.lastExec = map[string]any{"hostId": hostID, "command": opts.Command, "waitMs": waitVal}
	return map[string]any{"success": true, "taskId": "t-1", "output": "ok\n"}, nil
}
func (f *fakeAdapter) GetExecStatus(ctx context.Context, hostID, taskID string, offset *int) (map[string]any, error) {
	return map[string]any{"success": true, "taskId": taskID, "output": "status"}, nil
}
func (f *fakeAdapter) KillExec(ctx context.Context, hostID, taskID, signal string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeAdapter) ListExec(ctx context.Context, hostID string, limit *int) (map[string]any, error) {
	return map[string]any{"success": true, "tasks": []any{}}, nil
}
func (f *fakeAdapter) ListFiles(ctx context.Context, hostID, targetPath string) (map[string]any, error) {
	return map[string]any{"success": true, "entries": []any{}}, nil
}
func (f *fakeAdapter) ReadFileContent(ctx context.Context, hostID, targetPath string) (map[string]any, error) {
	if f.readResult != nil {
		return f.readResult, nil
	}
	return map[string]any{"success": true, "content": "hello"}, nil
}
func (f *fakeAdapter) SaveFileContent(ctx context.Context, hostID, targetPath, content string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeAdapter) CreateDirectory(ctx context.Context, hostID, parentPath, dirName string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeAdapter) DeleteItem(ctx context.Context, hostID, targetPath string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeAdapter) RenameFile(ctx context.Context, hostID, oldPath, newPath string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeAdapter) ListCronJobs(ctx context.Context, hostID string) (map[string]any, error) {
	return map[string]any{"success": true, "jobs": []any{}}, nil
}
func (f *fakeAdapter) AddCronJob(ctx context.Context, hostID string, body map[string]any) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeAdapter) UpdateCronJob(ctx context.Context, hostID, jobID string, body map[string]any) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeAdapter) DeleteCronJob(ctx context.Context, hostID, jobID string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeAdapter) TriggerCronJob(ctx context.Context, hostID, jobID string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeAdapter) GetCronJobLogs(ctx context.Context, hostID, jobID string, offset *int) (map[string]any, error) {
	return map[string]any{"success": true, "output": ""}, nil
}

func boolPtr(b bool) *bool { return &b }

func TestMcpEngineProtocolAndTools(t *testing.T) {
	adapter := &fakeAdapter{
		hosts: []HostEntry{
			{ID: "node-alpha-1", Name: "WebOne", Status: "online", Online: boolPtr(true)},
			{ID: "node-beta-2", Name: "WebTwo", Status: "offline", Online: boolPtr(false)},
			{ID: "node-gamma-3", Name: "db-1", Status: "online", Online: boolPtr(true)},
		},
	}
	eng := NewEngine(adapter, nil)
	ctx := context.Background()

	// Blank line
	if out, ok := eng.HandleRawLine(ctx, "   "); ok || out != "" {
		t.Fatalf("blank line got %q, %v", out, ok)
	}
	// Invalid JSON -> -32700
	if out, ok := eng.HandleRawLine(ctx, "{bad"); !ok || !strings.Contains(out, "-32700") {
		t.Fatalf("bad json got %q, %v", out, ok)
	}
	// Notification (no id) -> empty
	if out, ok := eng.HandleRawLine(ctx, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); ok || out != "" {
		t.Fatalf("notification got %q, %v", out, ok)
	}
	if out, ok := eng.HandleRawLine(ctx, `{"jsonrpc":"2.0","method":"ping"}`); ok || out != "" {
		t.Fatalf("missing id notification got %q, %v", out, ok)
	}
	// Empty batch -> -32600
	if out, ok := eng.HandleRawLine(ctx, `[]`); !ok || !strings.Contains(out, "-32600") {
		t.Fatalf("empty batch got %q, %v", out, ok)
	}
	// Initialize
	out, ok := eng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`)
	if !ok {
		t.Fatal("initialize returned ok=false")
	}
	var initResp map[string]any
	if err := json.Unmarshal([]byte(out), &initResp); err != nil {
		t.Fatal(err)
	}
	res := initResp["result"].(map[string]any)
	si := res["serverInfo"].(map[string]any)
	if si["name"] != "gt-mcp" || si["version"] != version.Get().Version {
		t.Fatalf("unexpected serverInfo: %+v", si)
	}
	// Ping
	if out, ok := eng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":2,"method":"ping"}`); !ok || !strings.Contains(out, `"result":{}`) {
		t.Fatalf("ping got %q", out)
	}
	// tools/list returns all 17 tools
	listOut, _ := eng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	var listResp map[string]any
	_ = json.Unmarshal([]byte(listOut), &listResp)
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 17 {
		t.Fatalf("len(tools) = %d, want 17", len(tools))
	}

	// Read-only policy filters tools/list and blocks gt_exec
	roEng := NewEngine(adapter, &SecurityPolicy{ReadOnly: true, AllowedNodes: []string{"node-alpha-1", "db-1"}})
	roListOut, _ := roEng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	var roListResp map[string]any
	_ = json.Unmarshal([]byte(roListOut), &roListResp)
	roTools := roListResp["result"].(map[string]any)["tools"].([]any)
	if len(roTools) != 7 {
		t.Fatalf("len(roTools) = %d, want 7", len(roTools))
	}
	execDeniedOut, _ := roEng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"gt_exec","arguments":{"node":"node-alpha-1","command":"ls"}}}`)
	if !strings.Contains(execDeniedOut, "is disabled in read-only mode") {
		t.Fatalf("expected read-only denial, got %s", execDeniedOut)
	}
	// Unknown tool returns isError: true
	unkOut, _ := roEng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`)
	if !strings.Contains(unkOut, `"isError":true`) {
		t.Fatalf("expected isError:true for unknown tool, got %s", unkOut)
	}

	// gt_list_nodes defaults to online-only and respects AllowedNodes
	lnOut, _ := roEng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"gt_list_nodes","arguments":{}}}`)
	if !strings.Contains(lnOut, "node-alpha-1") || strings.Contains(lnOut, "node-beta-2") {
		t.Fatalf("unexpected gt_list_nodes output: %s", lnOut)
	}

	// Node resolution: exact ID, case-insensitive name, unique prefix, ambiguous prefix, allowlist denial
	if id, _, err := ResolveTargetNode("node-alpha-1", adapter.hosts, nil); err != nil || id != "node-alpha-1" {
		t.Fatalf("exact ID failed: %q, %v", id, err)
	}
	if id, _, err := ResolveTargetNode("webone", adapter.hosts, nil); err != nil || id != "node-alpha-1" {
		t.Fatalf("case-insensitive name failed: %q, %v", id, err)
	}
	if id, _, err := ResolveTargetNode("db-", adapter.hosts, nil); err != nil || id != "node-gamma-3" {
		t.Fatalf("unique prefix failed: %q, %v", id, err)
	}
	if _, _, err := ResolveTargetNode("web", adapter.hosts, nil); err == nil || !strings.Contains(err.Error(), "Ambiguous") {
		t.Fatalf("expected ambiguous error, got %v", err)
	}
	if _, _, err := ResolveTargetNode("node-beta-2", adapter.hosts, &SecurityPolicy{AllowedNodes: []string{"node-alpha-1"}}); err == nil || !strings.Contains(err.Error(), "Access denied") {
		t.Fatalf("expected allowlist denial, got %v", err)
	}

	// gt_exec detach=true sets waitMs=0
	_, _ = eng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"gt_exec","arguments":{"node":"webone","command":"sleep 1","detach":true}}}`)
	if adapter.lastExec["waitMs"] != 0 || adapter.lastExec["hostId"] != "node-alpha-1" {
		t.Fatalf("detach lastExec = %+v", adapter.lastExec)
	}

	// gt_read_file binary rejection
	adapter.readResult = map[string]any{"success": true, "isBinary": true}
	binOut, _ := eng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"gt_read_file","arguments":{"node":"node-alpha-1","path":"/bin/ls"}}}`)
	if !strings.Contains(binOut, `"isError":true`) || !strings.Contains(binOut, "binary") {
		t.Fatalf("expected binary error, got %s", binOut)
	}

	// gt_read_file UTF-8 rune slicing & truncation
	adapter.readResult = map[string]any{"success": true, "content": "你好世界abcdef"}
	truncEng := NewEngine(adapter, &SecurityPolicy{MaxOutputChars: 4})
	readOut, _ := truncEng.HandleRawLine(ctx, `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"gt_read_file","arguments":{"node":"node-alpha-1","path":"/tmp/a.txt","offset":2,"limit":6}}}`)
	if !strings.Contains(readOut, "世界ab") || !strings.Contains(readOut, "[TRUNCATED: showing 4 of 6 chars. Use offset=6 to read more]") {
		t.Fatalf("unexpected UTF-8 truncation output: %s", readOut)
	}
}

func TestRestAdapterHeadersAndEndpoints(t *testing.T) {
	var seenKey string
	var seenPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenKey = r.Header.Get("x-admin-key")
		seenPaths = append(seenPaths, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/terminal/hosts":
			_, _ = w.Write([]byte(`{"hosts":[{"id":"h1","name":"alpha","status":"online"}]}`))
		default:
			_, _ = w.Write([]byte(`{"success":true}`))
		}
	}))
	defer srv.Close()

	ra := NewRestAdapter(srv.URL, "secret-k", nil)
	ctx := context.Background()
	hosts, err := ra.ListNodes(ctx)
	if err != nil || len(hosts) != 1 || hosts[0].ID != "h1" {
		t.Fatalf("ListNodes = %+v, err=%v", hosts, err)
	}
	if seenKey != "secret-k" {
		t.Fatalf("x-admin-key = %q, want secret-k", seenKey)
	}
	_, _ = ra.StartExec(ctx, "h1", ExecOptions{Command: "uname"})
	_, _ = ra.ReadFileContent(ctx, "h1", "/etc/hosts")
	_, _ = ra.ListCronJobs(ctx, "h1")
	if len(seenPaths) != 4 ||
		seenPaths[0] != "GET /api/terminal/hosts" ||
		seenPaths[1] != "POST /api/terminal/exec/h1" ||
		seenPaths[2] != "GET /api/terminal/files/h1/content?path=%2Fetc%2Fhosts" ||
		seenPaths[3] != "GET /api/terminal/cron/h1" {
		t.Fatalf("unexpected seenPaths: %+v", seenPaths)
	}
}

func TestRestAdapterHTTPStatusAndSizeLimit(t *testing.T) {
	defaultAdapter := NewRestAdapter("http://127.0.0.1:8000", "k", nil)
	if defaultAdapter.client.Timeout != 90*time.Second {
		t.Fatalf("default timeout = %v, want 90s", defaultAdapter.client.Timeout)
	}

	for _, code := range []int{401, 429, 500} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"error":"bad"}`))
		}))
		ra := NewRestAdapter(srv.URL, "k", nil)
		_, err := ra.ListNodes(context.Background())
		srv.Close()
		if err == nil {
			t.Fatalf("expected error for HTTP %d", code)
		}
	}

	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write(bytes.Repeat([]byte("a"), maxRestResponseBytes+10))
	}))
	defer bigSrv.Close()
	raBig := NewRestAdapter(bigSrv.URL, "k", nil)
	if _, err := raBig.ListNodes(context.Background()); err == nil {
		t.Fatal("expected error for oversized response body")
	}
}
