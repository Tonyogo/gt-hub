package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tonyogo/gt-hub/internal/config"
)

func newTestClientEnv(t *testing.T, serverURL, key string) (*ClientEnv, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, errBuf bytes.Buffer
	store := config.NewStore(t.TempDir())
	return &ClientEnv{
		Server: serverURL,
		Key:    key,
		Store:  store,
		Streams: IOStreams{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &errBuf,
		},
	}, &out, &errBuf
}

func TestRunVersion(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path != "/api/terminal/version" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":   "1.3.2",
			"gitCommit": "abc1234",
			"buildTime": "2026-12-23T00:00:00Z",
			"platform":  "linux/amd64",
		})
	}))
	defer srv.Close()

	// --client --json must skip HTTP call
	env, out, _ := newTestClientEnv(t, srv.URL, "k")
	if err := RunVersion(context.Background(), env, true, true); err != nil {
		t.Fatalf("RunVersion clientOnly json: %v", err)
	}
	if hits != 0 {
		t.Fatalf("expected 0 HTTP hits for clientOnly, got %d", hits)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal version json: %v", err)
	}
	if _, ok := parsed["server"]; ok {
		t.Fatalf("clientOnly output must not include server: %+v", parsed)
	}

	// remote --json
	out.Reset()
	if err := RunVersion(context.Background(), env, false, true); err != nil {
		t.Fatalf("RunVersion remote json: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected 1 HTTP hit, got %d", hits)
	}
	parsed = nil
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal remote version json: %v", err)
	}
	srvObj, ok := parsed["server"].(map[string]any)
	if !ok || srvObj["version"] != "1.3.2" || srvObj["url"] != srv.URL {
		t.Fatalf("unexpected server version obj: %+v", parsed)
	}

	// unreachable server prints Error: without non-zero exit
	srv.Close()
	out.Reset()
	if err := RunVersion(context.Background(), env, false, false); err != nil {
		t.Fatalf("RunVersion unreachable should return nil, got %v", err)
	}
	if !strings.Contains(out.String(), "Error:") {
		t.Fatalf("expected Error: line in output, got %q", out.String())
	}
}

func TestRunAuthLoginStatusLogout(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-admin-key")
		switch r.URL.Path {
		case "/api/auth/status":
			if mode == "404" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if key != "valid-key" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"authenticated": false})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"authenticated": true})
		case "/api/terminal/hosts":
			if key != "valid-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"hosts": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Missing key returns ExitCode 1 without mutating config.json
	env, out, errBuf := newTestClientEnv(t, srv.URL, "")
	env.Context = "staging"
	err := RunAuthLogin(context.Background(), env, nil)
	if ExitCode(err) != 1 {
		t.Fatalf("expected exit 1 on missing key, got %v", err)
	}
	if _, statErr := env.Store.GetContexts(); statErr != nil {
		t.Fatalf("store error: %v", statErr)
	}

	// 2. HTTP 401 returns ExitCode 1 without saving staging context
	errBuf.Reset()
	err = RunAuthLogin(context.Background(), env, []string{srv.URL, "bad-key"})
	if ExitCode(err) != 1 {
		t.Fatalf("expected exit 1 on 401, got %v", err)
	}
	ctxs, _ := env.Store.GetContexts()
	if _, exists := ctxs["staging"]; exists {
		t.Fatalf("failed login must not create context staging: %+v", ctxs)
	}

	// 3. Successful /api/auth/status login saves and activates context
	out.Reset()
	if err := RunAuthLogin(context.Background(), env, []string{srv.URL, "valid-key"}); err != nil {
		t.Fatalf("RunAuthLogin valid: %v", err)
	}
	cur, _ := env.Store.GetCurrentContext()
	if cur != "staging" {
		t.Fatalf("currentContext = %q, want staging", cur)
	}
	ctxs, _ = env.Store.GetContexts()
	if ctxs["staging"].Key != "valid-key" || ctxs["staging"].Server != srv.URL {
		t.Fatalf("unexpected staging context: %+v", ctxs["staging"])
	}

	// 4. Fallback to /api/terminal/hosts on HTTP 404
	mode = "404"
	env.Context = "prod"
	if err := RunAuthLogin(context.Background(), env, []string{srv.URL, "valid-key"}); err != nil {
		t.Fatalf("RunAuthLogin 404 fallback: %v", err)
	}
	cur, _ = env.Store.GetCurrentContext()
	if cur != "prod" {
		t.Fatalf("currentContext = %q, want prod", cur)
	}

	// 5. AuthStatus
	out.Reset()
	envStatus, outStatus, _ := newTestClientEnv(t, srv.URL, "valid-key")
	envStatus.Store = env.Store
	envStatus.Context = "prod"
	if err := RunAuthStatus(context.Background(), envStatus); err != nil {
		t.Fatalf("RunAuthStatus: %v", err)
	}
	if !strings.Contains(outStatus.String(), "Connected (HTTP 200 OK)") {
		t.Fatalf("unexpected status output: %q", outStatus.String())
	}

	// 6. AuthLogout single vs all
	if err := RunAuthLogout(envStatus, false); err != nil {
		t.Fatalf("RunAuthLogout single: %v", err)
	}
	ctxs, _ = env.Store.GetContexts()
	if ctxs["prod"].Key != "" || ctxs["staging"].Key != "valid-key" {
		t.Fatalf("unexpected keys after single logout: %+v", ctxs)
	}
	if err := RunAuthLogout(envStatus, true); err != nil {
		t.Fatalf("RunAuthLogout all: %v", err)
	}
	ctxs, _ = env.Store.GetContexts()
	if ctxs["staging"].Key != "" {
		t.Fatalf("expected all keys cleared, got %+v", ctxs)
	}
}

func TestRunConfigAndAgentName(t *testing.T) {
	env, out, _ := newTestClientEnv(t, "http://localhost:8000", "")

	s := "https://s1.example"
	k := "supersecret"
	if err := RunConfigSetContext(env, "alpha", &s, &k); err != nil {
		t.Fatalf("SetContext: %v", err)
	}
	if err := RunConfigUseContext(env, "alpha"); err != nil {
		t.Fatalf("UseContext: %v", err)
	}
	out.Reset()
	if err := RunConfigCurrentContext(env); err != nil {
		t.Fatalf("CurrentContext: %v", err)
	}
	if strings.TrimSpace(out.String()) != "alpha" {
		t.Fatalf("current context = %q", out.String())
	}

	// View masked vs raw
	out.Reset()
	if err := RunConfigView(env, false); err != nil {
		t.Fatalf("ConfigView masked: %v", err)
	}
	if strings.Contains(out.String(), "supersecret") || !strings.Contains(out.String(), "******") {
		t.Fatalf("masked ConfigView leaked secret: %q", out.String())
	}
	out.Reset()
	if err := RunConfigView(env, true); err != nil {
		t.Fatalf("ConfigView raw: %v", err)
	}
	if !strings.Contains(out.String(), "supersecret") {
		t.Fatalf("raw ConfigView missing secret: %q", out.String())
	}

	out.Reset()
	if err := RunConfigGetContexts(env); err != nil {
		t.Fatalf("GetContexts: %v", err)
	}
	if !strings.Contains(out.String(), "alpha") || !strings.Contains(out.String(), "https://s1.example") {
		t.Fatalf("unexpected GetContexts output: %q", out.String())
	}

	out.Reset()
	if err := RunConfigList(env); err != nil {
		t.Fatalf("ConfigList: %v", err)
	}
	if !strings.Contains(out.String(), `key    = "sup***"`) {
		t.Fatalf("unexpected ConfigList output: %q", out.String())
	}

	if err := RunConfigDeleteContext(env, "alpha"); err != nil {
		t.Fatalf("DeleteContext: %v", err)
	}
	if err := RunConfigUseContext(env, "nonexistent"); ExitCode(err) != 1 {
		t.Fatalf("expected exit 1 on nonexistent context, got %v", err)
	}

	// Agent name read/write
	out.Reset()
	if err := RunAgentName(env, "My_Box-01!"); err != nil {
		t.Fatalf("RunAgentName set: %v", err)
	}
	if !strings.Contains(out.String(), `"my_box-01"`) {
		t.Fatalf("unexpected RunAgentName set output: %q", out.String())
	}
	out.Reset()
	if err := RunAgentName(env, ""); err != nil {
		t.Fatalf("RunAgentName get: %v", err)
	}
	if !strings.Contains(out.String(), "my_box-01 (configured)") {
		t.Fatalf("unexpected RunAgentName get output: %q", out.String())
	}
}

func TestRunNodesAndPrune(t *testing.T) {
	nowMs := time.Now().UnixMilli()
	var pruned bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/terminal/hosts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hosts": []map[string]any{
					{"id": "h-local", "name": "box-a", "machineId": "MACH_LOCAL", "status": "online", "version": "1.0.0", "platform": "darwin", "ip": "127.0.0.1", "startTime": nowMs - 5000},
					{"id": "h-off", "name": "box-b", "machineId": "MACH_OTHER", "status": "offline", "version": "1.0.0", "platform": "linux", "ip": "10.0.0.2", "lastSeen": nowMs - 60000},
				},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/terminal/hosts/offline":
			pruned = true
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "prunedCount": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	env, out, _ := newTestClientEnv(t, srv.URL, "k")
	data, _ := env.Store.Load()
	data["machineId"] = "MACH_LOCAL"
	_ = env.Store.Save(data)

	// Online only
	if err := RunNodes(context.Background(), env, false, false, ""); err != nil {
		t.Fatalf("RunNodes online: %v", err)
	}
	if !strings.Contains(out.String(), "box-a (local)") || strings.Contains(out.String(), "box-b") {
		t.Fatalf("unexpected RunNodes online output: %q", out.String())
	}

	// -a includes offline
	out.Reset()
	if err := RunNodes(context.Background(), env, true, false, ""); err != nil {
		t.Fatalf("RunNodes all: %v", err)
	}
	if !strings.Contains(out.String(), "box-b") {
		t.Fatalf("expected offline host in -a output: %q", out.String())
	}

	// --format
	out.Reset()
	if err := RunNodes(context.Background(), env, true, false, "table {{.ID}}\t{{.Name}}"); err != nil {
		t.Fatalf("RunNodes format: %v", err)
	}
	if !strings.Contains(out.String(), "ID") || !strings.Contains(out.String(), "h-off") {
		t.Fatalf("unexpected format output: %q", out.String())
	}

	// prune
	out.Reset()
	if err := RunNodesPrune(context.Background(), env, false); err != nil {
		t.Fatalf("RunNodesPrune: %v", err)
	}
	if !pruned || !strings.Contains(out.String(), "Pruned 1 offline host(s).") {
		t.Fatalf("unexpected prune output: %q (pruned=%v)", out.String(), pruned)
	}
}

func TestRunTaskCommands(t *testing.T) {
	pollCount := 0
	var killedSignal string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/terminal/hosts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hosts": []map[string]any{{"id": "h1", "name": "node-1", "status": "online"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/terminal/exec/h1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"tasks": []map[string]any{
					{"taskId": "task-111", "command": "echo hi", "status": "completed", "exitCode": 0, "startTime": 1700000000000},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/terminal/exec/h1/task-111":
			pollCount++
			if pollCount == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success":      true,
					"taskId":       "task-111",
					"hostId":       "h1",
					"status":       "running",
					"stdout":       "line1\n",
					"outputOffset": 6,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":      true,
				"taskId":       "task-111",
				"hostId":       "h1",
				"status":       "completed",
				"exitCode":     0,
				"stdout":       "line2\n",
				"outputOffset": 12,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/terminal/exec/h1/task-111/kill":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			killedSignal, _ = body["signal"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	env, out, _ := newTestClientEnv(t, srv.URL, "k")

	// task ls
	if err := RunTaskList(context.Background(), env, "node-1", false, ""); err != nil {
		t.Fatalf("RunTaskList: %v", err)
	}
	if !strings.Contains(out.String(), "task-111") || !strings.Contains(out.String(), "echo hi") {
		t.Fatalf("unexpected RunTaskList output: %q", out.String())
	}

	// task logs (follow=false, empty taskId picks latest)
	out.Reset()
	pollCount = 1 // force completed on first hit
	if err := RunTaskLogs(context.Background(), env, "node-1", "", false, 10*time.Millisecond, false); err != nil {
		t.Fatalf("RunTaskLogs one-shot: %v", err)
	}
	if !strings.Contains(out.String(), "Task:     task-111") || !strings.Contains(out.String(), "line2") {
		t.Fatalf("unexpected RunTaskLogs output: %q", out.String())
	}

	// task logs -f
	out.Reset()
	pollCount = 0
	if err := RunTaskLogs(context.Background(), env, "node-1", "111", true, 5*time.Millisecond, false); err != nil {
		t.Fatalf("RunTaskLogs follow: %v", err)
	}
	if out.String() != "line1\nline2\n" {
		t.Fatalf("unexpected follow output: %q", out.String())
	}

	// task kill
	out.Reset()
	if err := RunTaskKill(context.Background(), env, "node-1", "111", "SIGKILL", false); err != nil {
		t.Fatalf("RunTaskKill: %v", err)
	}
	if killedSignal != "SIGKILL" || !strings.Contains(out.String(), "Kill signal sent to task [task-111]") {
		t.Fatalf("unexpected kill result: signal=%q out=%q", killedSignal, out.String())
	}
}

func TestRunCronCommands(t *testing.T) {
	var createdBody map[string]any
	var patchedStatus string
	var deleted, triggered bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/terminal/hosts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"hosts": []map[string]any{{"id": "h1", "name": "node-1", "status": "online"}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/terminal/cron/h1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": []map[string]any{
					{"id": "job-1", "name": "nightly", "cron": "0 2 * * *", "status": "active"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/terminal/cron/h1":
			_ = json.NewDecoder(r.Body).Decode(&createdBody)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"id": "job-2", "name": createdBody["name"]},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/terminal/cron/h1/job-1":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			patchedStatus, _ = body["status"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/terminal/cron/h1/job-1":
			deleted = true
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		case r.Method == http.MethodPost && r.URL.Path == "/api/terminal/cron/h1/job-1/run":
			triggered = true
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/terminal/cron/h1/job-1/logs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"output": "cron ok\n", "offset": 8, "status": "completed"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	env, out, _ := newTestClientEnv(t, srv.URL, "k")

	// Invalid 6-part cron expression
	err := RunCronAdd(context.Background(), env, CronAddOpts{
		Node: "node-1", Name: "bad", Expr: "* * * * * *", Cmd: "echo 1",
	})
	if ExitCode(err) != 1 || !strings.Contains(err.Error(), "Invalid cron expression") {
		t.Fatalf("expected invalid 6-part cron error, got %v", err)
	}

	// Missing --cmd and --script
	err = RunCronAdd(context.Background(), env, CronAddOpts{
		Node: "node-1", Name: "nocmd", Expr: "*/5 * * * *",
	})
	if ExitCode(err) != 1 {
		t.Fatalf("expected error when both cmd and script missing, got %v", err)
	}

	// Valid 5-part cron expression
	err = RunCronAdd(context.Background(), env, CronAddOpts{
		Node: "node-1", Name: "heartbeat", Expr: "*/5 * * * *", Cmd: "echo alive", Concurrency: "allow", Paused: true,
	})
	if err != nil {
		t.Fatalf("RunCronAdd valid: %v", err)
	}
	if createdBody["source"] != "command" || createdBody["concurrency"] != "allow" || createdBody["status"] != "paused" {
		t.Fatalf("unexpected cron payload: %+v", createdBody)
	}

	out.Reset()
	if err := RunCronList(context.Background(), env, "node-1", false, ""); err != nil {
		t.Fatalf("RunCronList: %v", err)
	}
	if !strings.Contains(out.String(), "nightly") {
		t.Fatalf("unexpected RunCronList output: %q", out.String())
	}

	if err := RunCronUpdateStatus(context.Background(), env, "node-1", "job-1", "paused"); err != nil || patchedStatus != "paused" {
		t.Fatalf("RunCronUpdateStatus pause: err=%v status=%q", err, patchedStatus)
	}
	if err := RunCronUpdateStatus(context.Background(), env, "node-1", "job-1", "active"); err != nil || patchedStatus != "active" {
		t.Fatalf("RunCronUpdateStatus resume: err=%v status=%q", err, patchedStatus)
	}
	if err := RunCronRun(context.Background(), env, "node-1", "job-1"); err != nil || !triggered {
		t.Fatalf("RunCronRun: err=%v triggered=%v", err, triggered)
	}
	out.Reset()
	if err := RunCronLogs(context.Background(), env, "node-1", "job-1", false, 10*time.Millisecond); err != nil {
		t.Fatalf("RunCronLogs: %v", err)
	}
	if out.String() != "cron ok\n" {
		t.Fatalf("unexpected RunCronLogs output: %q", out.String())
	}
	if err := RunCronDelete(context.Background(), env, "node-1", "job-1"); err != nil || !deleted {
		t.Fatalf("RunCronDelete: err=%v deleted=%v", err, deleted)
	}
}
