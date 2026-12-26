package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tonyogo/gt-hub/internal/client"
	"github.com/Tonyogo/gt-hub/internal/protocol"
	"github.com/Tonyogo/gt-hub/internal/version"
)

func TestRootHelpAndVersion(t *testing.T) {
	var out, errOut bytes.Buffer
	cmd := newRootCmd(strings.NewReader(""), &out, &errOut)
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute(): %v", err)
	}
	if !strings.Contains(out.String(), "gt (Gemini Terminal)") {
		t.Fatalf("help output missing banner: %q", out.String())
	}

	// -v flag
	out.Reset()
	errOut.Reset()
	cmdV := newRootCmd(strings.NewReader(""), &out, &errOut)
	cmdV.SetArgs([]string{"-v"})
	if err := cmdV.Execute(); err != nil {
		t.Fatalf("Execute(-v): %v", err)
	}
	wantV := version.FormatShort(version.Get())
	if !strings.Contains(out.String(), wantV) {
		t.Fatalf("-v output = %q, want %q", out.String(), wantV)
	}

	// version --client --json
	out.Reset()
	errOut.Reset()
	cmdVer := newRootCmd(strings.NewReader(""), &out, &errOut)
	cmdVer.SetArgs([]string{"version", "--client", "--json"})
	if err := cmdVer.Execute(); err != nil {
		t.Fatalf("Execute(version --client --json): %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid json: %v (%q)", err, out.String())
	}
	clientObj, ok := parsed["client"].(map[string]any)
	if !ok {
		t.Fatalf("missing client object: %+v", parsed)
	}
	for _, k := range []string{"version", "gitCommit", "buildTime", "platform"} {
		if _, exists := clientObj[k]; !exists {
			t.Fatalf("client missing key %q: %+v", k, clientObj)
		}
	}
}

func TestMcpCommandStdioAndLargeLine(t *testing.T) {
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}, "\n") + "\n"

	var out, errOut bytes.Buffer
	cmd := newRootCmd(strings.NewReader(input), &out, &errOut)
	cmd.SetArgs([]string{"mcp", "--read-only"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp Execute: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 response lines, got %d: %q", len(lines), out.String())
	}

	var listResp map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) == 0 {
		t.Fatal("expected non-empty read-only tools")
	}
	for _, rawTool := range tools {
		tool := rawTool.(map[string]any)
		ann, _ := tool["annotations"].(map[string]any)
		if ro, _ := ann["readOnly"].(bool); !ro {
			t.Fatalf("non-readOnly tool exposed in --read-only mode: %+v", tool)
		}
	}

	// >100KB single-line JSON-RPC request must not fail with scanner token-too-long
	bigPayload := strings.Repeat("a", 120*1024)
	bigLine := `{"jsonrpc":"2.0","id":99,"method":"unknown_big","params":{"blob":"` + bigPayload + `"}}` + "\n"
	out.Reset()
	errOut.Reset()
	cmdBig := newRootCmd(strings.NewReader(bigLine), &out, &errOut)
	cmdBig.SetArgs([]string{"mcp"})
	if err := cmdBig.Execute(); err != nil {
		t.Fatalf("mcp big line failed: %v", err)
	}
	if !strings.Contains(out.String(), `"id":99`) || !strings.Contains(out.String(), `-32601`) {
		t.Fatalf("unexpected big line response: %q", out.String())
	}
}

func TestStage1CommandRegistration(t *testing.T) {
	var out, errOut bytes.Buffer
	root := newRootCmd(strings.NewReader(""), &out, &errOut)

	checkPaths := [][]string{
		{"version"},
		{"nodes"},
		{"nodes", "prune"},
		{"ps"},
		{"exec"},
		{"cp"},
		{"forward"},
		{"proxy"},
		{"speedtest"},
		{"task", "ls"},
		{"task", "list"},
		{"task", "logs"},
		{"task", "kill"},
		{"cron", "ls"},
		{"cron", "list"},
		{"cron", "add"},
		{"cron", "rm"},
		{"cron", "remove"},
		{"cron", "delete"},
		{"cron", "pause"},
		{"cron", "resume"},
		{"cron", "run"},
		{"cron", "logs"},
		{"agent", "start"},
		{"agent", "stop"},
		{"agent", "restart"},
		{"agent", "status"},
		{"agent", "logs"},
		{"agent", "name"},
		{"auth", "login"},
		{"auth", "status"},
		{"auth", "logout"},
		{"login"},
		{"logout"},
		{"config", "get-contexts"},
		{"config", "current-context"},
		{"config", "use-context"},
		{"config", "set-context"},
		{"config", "delete-context"},
		{"config", "view"},
		{"config", "list"},
		{"mcp"},
	}

	for _, path := range checkPaths {
		found, _, err := root.Find(path)
		if err != nil || found == nil || found == root {
			t.Fatalf("command path %v not registered: found=%v err=%v", path, found, err)
		}
	}
}

func TestStage1VersionRemoteAndConfigDispatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/version" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-admin-key") != "sec" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":   "1.3.2-srv",
			"gitCommit": "deadbeef",
			"buildTime": "2026-12-23T00:00:00Z",
			"platform":  "linux/amd64",
		})
	}))
	defer srv.Close()

	// Remote version via -s and -k
	var out, errOut bytes.Buffer
	cmd := newRootCmd(strings.NewReader(""), &out, &errOut)
	cmd.SetArgs([]string{"version", "--json", "-s", srv.URL, "-k", "sec"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("version --json remote: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	srvObj, ok := parsed["server"].(map[string]any)
	if !ok || srvObj["version"] != "1.3.2-srv" {
		t.Fatalf("unexpected server version: %+v", parsed)
	}

	// Config contexts against temp GT_CONFIG_DIR
	t.Setenv("GT_CONFIG_DIR", t.TempDir())
	out.Reset()
	errOut.Reset()
	cmdCfg := newRootCmd(strings.NewReader(""), &out, &errOut)
	cmdCfg.SetArgs([]string{"config", "set-context", "staging", "-s", "https://s.example", "-k", "sec"})
	if err := cmdCfg.Execute(); err != nil {
		t.Fatalf("set-context: %v", err)
	}

	out.Reset()
	cmdUse := newRootCmd(strings.NewReader(""), &out, &errOut)
	cmdUse.SetArgs([]string{"config", "use-context", "staging"})
	if err := cmdUse.Execute(); err != nil {
		t.Fatalf("use-context: %v", err)
	}

	out.Reset()
	cmdCur := newRootCmd(strings.NewReader(""), &out, &errOut)
	cmdCur.SetArgs([]string{"config", "current-context"})
	if err := cmdCur.Execute(); err != nil {
		t.Fatalf("current-context: %v", err)
	}
	if strings.TrimSpace(out.String()) != "staging" {
		t.Fatalf("current-context = %q, want staging", out.String())
	}
}

func TestStage1ExecPassthroughAndExitError(t *testing.T) {
	var gotCmd string
	var gotTTY bool
	var gotInteractive bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/terminal/hosts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hosts": []map[string]any{{"id": "h1", "name": "node-1", "status": "online"}},
			})
		case "/api/terminal/exec-ws":
			conn, err := protocol.Accept(w, r, false)
			if err != nil {
				return
			}
			defer conn.Close(1000, "")
			_, msg, err := conn.ReadMessage(r.Context())
			if err != nil {
				return
			}
			var start map[string]any
			_ = json.Unmarshal(msg, &start)
			gotCmd, _ = start["command"].(string)
			gotTTY, _ = start["tty"].(bool)
			gotInteractive, _ = start["interactive"].(bool)

			_ = conn.SendText(r.Context(), `{"type":"exec_started","capabilities":{"stdinEof":true}}`)
			_ = conn.SendBinary(r.Context(), []byte("ok\n"))
			_ = conn.SendText(r.Context(), `{"type":"exec_exit","exitCode":23}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	cmd := newRootCmd(strings.NewReader(""), &out, &errOut)
	// Test -w /app before -s/-k and --unknown-flag passthrough after host
	cmd.SetArgs([]string{"exec", "-w", "/app", "-s", srv.URL, "-k", "sec", "-it", "node-1", "ls", "-la", "--unknown-flag"})
	err := cmd.Execute()
	if client.ExitCode(err) != 23 {
		t.Fatalf("expected ExitCode 23, got %v (code=%d)", err, client.ExitCode(err))
	}
	if gotCmd != "ls -la --unknown-flag" || !gotTTY || !gotInteractive {
		t.Fatalf("unexpected exec start: cmd=%q tty=%v interactive=%v", gotCmd, gotTTY, gotInteractive)
	}
}

func TestStage2AgentCommandRegistrationAndStatus(t *testing.T) {
	t.Setenv("GT_CONFIG_DIR", t.TempDir())
	var out, errOut bytes.Buffer
	root := newRootCmd(strings.NewReader(""), &out, &errOut)

	startCmd, _, err := root.Find([]string{"agent", "start"})
	if err != nil || startCmd == nil {
		t.Fatalf("agent start not found: %v", err)
	}
	for _, flagName := range []string{"permission-mode", "workspace", "no-proxy", "internal-daemon"} {
		if startCmd.Flags().Lookup(flagName) == nil {
			t.Fatalf("agent start missing flag %q", flagName)
		}
	}

	logsCmd, _, err := root.Find([]string{"agent", "logs"})
	if err != nil || logsCmd == nil {
		t.Fatalf("agent logs not found: %v", err)
	}
	for _, flagName := range []string{"follow", "lines"} {
		if logsCmd.Flags().Lookup(flagName) == nil {
			t.Fatalf("agent logs missing flag %q", flagName)
		}
	}

	// agent status when not running should succeed and print "No background agent running."
	out.Reset()
	errOut.Reset()
	cmdStatus := newRootCmd(strings.NewReader(""), &out, &errOut)
	cmdStatus.SetArgs([]string{"agent", "status"})
	if err := cmdStatus.Execute(); err != nil {
		t.Fatalf("agent status failed: %v", err)
	}
	if !strings.Contains(out.String(), "No background agent running.") {
		t.Fatalf("unexpected agent status output: %q", out.String())
	}
}

func TestStage3HubCommandRegistration(t *testing.T) {
	var out, errOut bytes.Buffer
	root := newRootCmd(strings.NewReader(""), &out, &errOut)

	hubCmd, _, err := root.Find([]string{"hub"})
	if err != nil || hubCmd == nil {
		t.Fatalf("hub command not found: %v", err)
	}
	if len(hubCmd.Aliases) == 0 || hubCmd.Aliases[0] != "server" {
		t.Fatalf("expected alias 'server' on hub command, got %v", hubCmd.Aliases)
	}
	for _, flagName := range []string{"host", "port", "key", "no-ui", "no-local-agent", "log-level", "time-zone"} {
		if hubCmd.Flags().Lookup(flagName) == nil {
			t.Fatalf("hub command missing flag %q", flagName)
		}
	}

	serverCmd, _, err := root.Find([]string{"server"})
	if err != nil || serverCmd == nil || serverCmd.Name() != "hub" {
		t.Fatalf("server alias lookup failed: cmd=%v err=%v", serverCmd, err)
	}
}
