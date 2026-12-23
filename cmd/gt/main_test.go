package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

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
