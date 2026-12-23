package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExitErrorAndCode(t *testing.T) {
	if got := ExitCode(nil); got != 0 {
		t.Fatalf("ExitCode(nil) = %d, want 0", got)
	}
	if got := ExitCode(errors.New("plain")); got != 1 {
		t.Fatalf("ExitCode(plain) = %d, want 1", got)
	}
	err := &ExitError{Code: 42, Msg: "boom"}
	if got := ExitCode(err); got != 42 {
		t.Fatalf("ExitCode(ExitError) = %d, want 42", got)
	}
	if err.Error() != "boom" {
		t.Fatalf("ExitError.Error() = %q, want %q", err.Error(), "boom")
	}
	silent := &ExitError{Code: 2}
	if silent.Error() != "" {
		t.Fatalf("silent ExitError.Error() = %q, want empty", silent.Error())
	}
}

func TestQuoteShellArg(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"foo_bar-1.0/a:b@c", "foo_bar-1.0/a:b@c"},
		{"hello world", "'hello world'"},
		{"it's", "'it'\\''s'"},
		{"", "''"},
		{"a$b", "'a$b'"},
	}
	for _, tc := range cases {
		if got := QuoteShellArg(tc.in); got != tc.want {
			t.Errorf("QuoteShellArg(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRemoteSpecParsing(t *testing.T) {
	cases := []struct {
		in       string
		remote   bool
		wantHost string
		wantPath string
	}{
		{`C:\tmp\a.txt`, false, "", ""},
		{`D:/foo`, false, "", ""},
		{"/local/path", false, "", ""},
		{":leading", false, "", ""},
		{"node-1:/tmp/a", true, "node-1", "/tmp/a"},
		{"node-1:", true, "node-1", "."},
		{" node-1 : /var/log ", true, "node-1", "/var/log"},
	}
	for _, tc := range cases {
		gotRemote := IsRemoteSpec(tc.in)
		if gotRemote != tc.remote {
			t.Errorf("IsRemoteSpec(%q) = %v, want %v", tc.in, gotRemote, tc.remote)
		}
		if tc.remote {
			h, p := ParseRemoteSpec(tc.in)
			if h != tc.wantHost || p != tc.wantPath {
				t.Errorf("ParseRemoteSpec(%q) = (%q, %q), want (%q, %q)", tc.in, h, p, tc.wantHost, tc.wantPath)
			}
		}
	}
}

func TestResolveEndpointURLAndWs(t *testing.T) {
	got, err := ResolveEndpointURL("https://hub.example/sub/", "/api/terminal/hosts?a=1", map[string]string{"b": "2", "empty": ""})
	if err != nil {
		t.Fatalf("ResolveEndpointURL error: %v", err)
	}
	want := "https://hub.example/sub/api/terminal/hosts?a=1&b=2"
	if got != want {
		t.Fatalf("ResolveEndpointURL = %q, want %q", got, want)
	}

	gotNoScheme, err := ResolveEndpointURL("127.0.0.1:8000", "/api/terminal/version", nil)
	if err != nil {
		t.Fatalf("ResolveEndpointURL(no scheme) error: %v", err)
	}
	if gotNoScheme != "http://127.0.0.1:8000/api/terminal/version" {
		t.Fatalf("ResolveEndpointURL(no scheme) = %q", gotNoScheme)
	}

	wsURL, err := ResolveWsEndpointURL("https://hub.example/sub", "/api/terminal/exec-ws", map[string]string{
		"hostId":      "n1",
		"key":         "secret1",
		"X-Admin-Key": "secret2",
		"admin_key":   "secret3",
		"ticket":      "t1",
		"timezone":    "UTC",
	})
	if err != nil {
		t.Fatalf("ResolveWsEndpointURL error: %v", err)
	}
	if wsURL != "wss://hub.example/sub/api/terminal/exec-ws?hostId=n1" {
		t.Fatalf("ResolveWsEndpointURL = %q", wsURL)
	}

	wsHTTP, err := ResolveWsEndpointURL("http://localhost:8000", "/api/terminal/proxy-ws", map[string]string{"hostId": "h1"})
	if err != nil {
		t.Fatalf("ResolveWsEndpointURL http error: %v", err)
	}
	if wsHTTP != "ws://localhost:8000/api/terminal/proxy-ws?hostId=h1" {
		t.Fatalf("ResolveWsEndpointURL http = %q", wsHTTP)
	}
}

func TestFormatTemplate(t *testing.T) {
	items := []map[string]any{
		{"taskId": "t-1", "name": "alpha", "exitCode": 0},
		{"id": "t-2", "name": "beta", "exitCode": 1},
	}

	plain := FormatTemplate(`{{.ID}}\t{{.Name}}\n`, items)
	if plain != "t-1\talpha\n\nt-2\tbeta\n" {
		t.Fatalf("plain FormatTemplate = %q", plain)
	}

	tbl := FormatTemplate("table {{.ID}}\t{{.ExitCode}}", items)
	lines := strings.Split(tbl, "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d: %q", len(lines), tbl)
	}
	if !strings.HasPrefix(lines[0], "ID") || !strings.Contains(lines[0], "EXIT CODE") {
		t.Fatalf("unexpected table header: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "t-1") || !strings.HasSuffix(lines[1], "0") {
		t.Fatalf("unexpected row 1: %q", lines[1])
	}
	if !strings.HasPrefix(lines[2], "t-2") || !strings.HasSuffix(lines[2], "1") {
		t.Fatalf("unexpected row 2: %q", lines[2])
	}
}

func TestResolveHost(t *testing.T) {
	hosts := []map[string]any{
		{"id": "host-abc1", "name": "Alpha", "status": "online"},
		{"id": "host-abc2", "name": "alpha-2", "status": "offline"},
		{"id": "host-dup1", "name": "dup", "status": "online"},
		{"id": "host-dup2", "name": "dup", "status": "online"},
		{"id": "host-pref1", "name": "pref-one", "status": "online"},
		{"id": "host-pref2", "name": "pref-two", "status": "offline"},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/terminal/hosts" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-admin-key") != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"hosts": hosts})
	}))
	defer srv.Close()

	env := &ClientEnv{Server: srv.URL, Key: "secret"}
	ctx := context.Background()

	// Exact ID
	id, name, err := ResolveHost(ctx, env, "host-abc2")
	if err != nil || id != "host-abc2" || name != "alpha-2" {
		t.Fatalf("exact ID = (%q, %q, %v)", id, name, err)
	}

	// Exact case-sensitive name
	id, _, err = ResolveHost(ctx, env, "Alpha")
	if err != nil || id != "host-abc1" {
		t.Fatalf("exact name = (%q, %v)", id, err)
	}

	// Exact case-insensitive name
	id, _, err = ResolveHost(ctx, env, "alpha")
	if err != nil || id != "host-abc1" {
		t.Fatalf("case-insensitive name = (%q, %v)", id, err)
	}

	// Multiple online exact name match -> ambiguous
	if _, _, err := ResolveHost(ctx, env, "dup"); err == nil || !strings.Contains(err.Error(), "Ambiguous") {
		t.Fatalf("expected ambiguous error for dup, got %v", err)
	}

	// Multiple prefix match disambiguated by single online host
	id, _, err = ResolveHost(ctx, env, "pref-")
	if err != nil || id != "host-pref1" {
		t.Fatalf("prefix single online = (%q, %v)", id, err)
	}

	// Unique prefix
	id, _, err = ResolveHost(ctx, env, "host-abc2")
	if err != nil || id != "host-abc2" {
		t.Fatalf("unique prefix = (%q, %v)", id, err)
	}

	// Missing host
	if _, _, err := ResolveHost(ctx, env, "nonexistent"); err == nil || !strings.Contains(err.Error(), "No such host") {
		t.Fatalf("expected No such host, got %v", err)
	}
}

func TestResolveTaskID(t *testing.T) {
	tasks := []map[string]any{
		{"taskId": "task-aaa-111"},
		{"taskId": "task-aaa-222"},
		{"taskId": "task-bbb-333"},
	}

	if id, err := ResolveTaskID(tasks, "task-aaa-111"); err != nil || id != "task-aaa-111" {
		t.Fatalf("exact task = (%q, %v)", id, err)
	}
	if id, err := ResolveTaskID(tasks, "bbb"); err != nil || id != "task-bbb-333" {
		t.Fatalf("unique substring task = (%q, %v)", id, err)
	}
	if _, err := ResolveTaskID(tasks, "task-aaa"); err == nil || !strings.Contains(err.Error(), "Ambiguous") {
		t.Fatalf("expected ambiguous task error, got %v", err)
	}
	if _, err := ResolveTaskID(tasks, "zzz"); err == nil || !strings.Contains(err.Error(), "No such task") {
		t.Fatalf("expected missing task error, got %v", err)
	}
}

func TestTimeAndDurationFormatters(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	nowMs := now.UnixMilli()

	if got := FormatRelativeTime(0, now); got != "Never" {
		t.Fatalf("FormatRelativeTime(0) = %q", got)
	}
	if got := FormatRelativeTime(nowMs-5000, now); got != "Just now" {
		t.Fatalf("FormatRelativeTime(5s) = %q", got)
	}
	if got := FormatRelativeTime(nowMs-25_000, now); got != "25s ago" {
		t.Fatalf("FormatRelativeTime(25s) = %q", got)
	}
	if got := FormatRelativeTime(nowMs-120_000, now); got != "2m ago" {
		t.Fatalf("FormatRelativeTime(2m) = %q", got)
	}
	if got := FormatRelativeTime(nowMs-7_200_000, now); got != "2h ago" {
		t.Fatalf("FormatRelativeTime(2h) = %q", got)
	}
	if got := FormatRelativeTime(nowMs-172_800_000, now); got != "2d ago" {
		t.Fatalf("FormatRelativeTime(2d) = %q", got)
	}

	if got := FormatFutureTime(0, now); got != "-" {
		t.Fatalf("FormatFutureTime(0) = %q", got)
	}
	if got := FormatFutureTime(nowMs-1000, now); got != "Due now" {
		t.Fatalf("FormatFutureTime(past) = %q", got)
	}
	if got := FormatFutureTime(nowMs+25_000, now); got != "in 25s" {
		t.Fatalf("FormatFutureTime(25s) = %q", got)
	}
	if got := FormatFutureTime(nowMs+180_000, now); got != "in 3m" {
		t.Fatalf("FormatFutureTime(3m) = %q", got)
	}
	if got := FormatFutureTime(nowMs+7_200_000, now); got != "in 2h" {
		t.Fatalf("FormatFutureTime(2h) = %q", got)
	}
	if got := FormatFutureTime(nowMs+172_800_000, now); got != "in 2d" {
		t.Fatalf("FormatFutureTime(2d) = %q", got)
	}

	if got := FormatDuration(nil); got != "-" {
		t.Fatalf("FormatDuration(nil) = %q", got)
	}
	ms500 := int64(500)
	if got := FormatDuration(&ms500); got != "500ms" {
		t.Fatalf("FormatDuration(500) = %q", got)
	}
	ms2500 := int64(2500)
	if got := FormatDuration(&ms2500); got != "2.5s" {
		t.Fatalf("FormatDuration(2500) = %q", got)
	}
	ms90k := int64(90_000)
	if got := FormatDuration(&ms90k); got != "1.5m" {
		t.Fatalf("FormatDuration(90000) = %q", got)
	}
}
