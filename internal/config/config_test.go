package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestConfigStoreEmptyAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".gt")
	store := NewStore(dir)

	data, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	mid, _ := data["machineId"].(string)
	if len(mid) != 12 {
		t.Fatalf("machineId = %q (len=%d), want 12-char hex", mid, len(mid))
	}
	ctx, err := store.GetCurrentContext()
	if err != nil || ctx != "default" {
		t.Fatalf("currentContext = %q, err=%v", ctx, err)
	}
	contexts, err := store.GetContexts()
	if err != nil {
		t.Fatalf("GetContexts: %v", err)
	}
	def, ok := contexts["default"]
	if !ok || def.Server != DefaultServerURL || def.Key != "" {
		t.Fatalf("default context = %+v, ok=%v", def, ok)
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("dir perm = %o, want 700", dirInfo.Mode().Perm())
		}
		fileInfo, err := os.Stat(store.ConfigFile())
		if err != nil {
			t.Fatalf("stat file: %v", err)
		}
		if fileInfo.Mode().Perm() != 0o600 {
			t.Fatalf("file perm = %o, want 600", fileInfo.Mode().Perm())
		}
	}
}

func TestConfigStoreLegacyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	legacy := []byte(`{"server":"https://hub.example","key":"old","customField":123}`)
	if err := os.WriteFile(store.ConfigFile(), legacy, 0o600); err != nil {
		t.Fatalf("write legacy: %v", err)
	}

	data, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if data["customField"] != float64(123) {
		t.Fatalf("customField lost: %+v", data)
	}
	contexts, err := store.GetContexts()
	if err != nil {
		t.Fatalf("GetContexts: %v", err)
	}
	if contexts["default"].Server != "https://hub.example" || contexts["default"].Key != "old" {
		t.Fatalf("default context = %+v", contexts["default"])
	}

	// Re-read raw file to verify unknown keys persisted
	raw, err := os.ReadFile(store.ConfigFile())
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	var reloaded map[string]any
	if err := json.Unmarshal(raw, &reloaded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if reloaded["customField"] != float64(123) {
		t.Fatalf("customField not saved: %+v", reloaded)
	}
}

func TestConfigStoreContextsAndPrecedence(t *testing.T) {
	store := NewStore(t.TempDir())
	s := "https://prod.example"
	k := "prod-key"
	if err := store.SetContext("prod", &s, &k); err != nil {
		t.Fatalf("SetContext: %v", err)
	}
	if err := store.UseContext("prod"); err != nil {
		t.Fatalf("UseContext: %v", err)
	}
	cur, _ := store.GetCurrentContext()
	if cur != "prod" {
		t.Fatalf("current = %q, want prod", cur)
	}

	// Precedence: CLI > env > context
	eff, err := store.GetEffectiveConfig("", "", "", map[string]string{})
	if err != nil {
		t.Fatalf("GetEffectiveConfig: %v", err)
	}
	if eff.Server != s || eff.Key != k || eff.Context != "prod" {
		t.Fatalf("eff context = %+v", eff)
	}

	effEnv, err := store.GetEffectiveConfig("", "", "", map[string]string{
		"GT_SERVER": "https://env.example",
		"GT_KEY":    "env-key",
	})
	if err != nil {
		t.Fatalf("GetEffectiveConfig env: %v", err)
	}
	if effEnv.Server != "https://env.example" || effEnv.Key != "env-key" {
		t.Fatalf("effEnv = %+v", effEnv)
	}

	effAdminEnv, err := store.GetEffectiveConfig("", "", "", map[string]string{
		"ADMIN_SECRET_KEY": "admin-key",
		"GT_KEY":           "gt-key",
	})
	if err != nil {
		t.Fatalf("GetEffectiveConfig admin env: %v", err)
	}
	if effAdminEnv.Key != "admin-key" {
		t.Fatalf("ADMIN_SECRET_KEY should beat GT_KEY, got %q", effAdminEnv.Key)
	}

	effCLI, err := store.GetEffectiveConfig("https://cli.example", "cli-key", "default", map[string]string{
		"GT_SERVER":        "https://env.example",
		"ADMIN_SECRET_KEY": "admin-key",
	})
	if err != nil {
		t.Fatalf("GetEffectiveConfig cli: %v", err)
	}
	if effCLI.Server != "https://cli.example" || effCLI.Key != "cli-key" || effCLI.Context != "default" {
		t.Fatalf("effCLI = %+v", effCLI)
	}

	// DeleteContext cases
	if _, err := store.DeleteContext("nonexistent"); err == nil {
		t.Fatal("expected error deleting nonexistent context")
	}
	reset, err := store.DeleteContext("prod")
	if err != nil || reset {
		t.Fatalf("DeleteContext(prod) reset=%v err=%v", reset, err)
	}
	cur, _ = store.GetCurrentContext()
	if cur != "default" {
		t.Fatalf("after deleting active, current = %q, want default", cur)
	}
	reset, err = store.DeleteContext("default")
	if err != nil || !reset {
		t.Fatalf("DeleteContext(default) reset=%v err=%v", reset, err)
	}
}

func TestConfigStoreAgentName(t *testing.T) {
	store := NewStore(t.TempDir())

	if err := store.SetAgentName("!!!"); err == nil {
		t.Fatal("expected error for invalid agent name")
	}
	if err := store.SetAgentName("My Host!"); err != nil {
		t.Fatalf("SetAgentName: %v", err)
	}
	got, err := store.GetAgentName()
	if err != nil || got != "my-host" {
		t.Fatalf("GetAgentName = %q, err=%v", got, err)
	}

	res := store.ResolveAgentName(map[string]string{"GT_AGENT_NAME": " Env Node! "})
	if res.Name != "env-node" || res.Source != "environment" {
		t.Fatalf("ResolveAgentName env = %+v", res)
	}

	resCfg := store.ResolveAgentName(map[string]string{})
	if resCfg.Name != "my-host" || resCfg.Source != "configured" {
		t.Fatalf("ResolveAgentName configured = %+v", resCfg)
	}

	emptyStore := NewStore(t.TempDir())
	resDef := emptyStore.ResolveAgentName(map[string]string{})
	if resDef.Name == "" || resDef.Source != "default" {
		t.Fatalf("ResolveAgentName default = %+v", resDef)
	}
}

func TestLoadHubConfig(t *testing.T) {
	empty := func(string) string { return "" }
	cfg := LoadHubConfig(empty)
	if cfg.Host != "0.0.0.0" || cfg.Port != 8000 || cfg.AdminSecretKey != "gt-hub" || cfg.LogLevel != "info" || cfg.TimeZone != "Asia/Shanghai" || !cfg.EnableUI || !cfg.ForwardProxyEnabled || !cfg.ForwardProxyLanNoAuth || !cfg.LocalAgentEnabled {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	env := map[string]string{
		"GT_HOST":                      "127.0.0.1",
		"PORT":                         "9090",
		"ADMIN_SECRET_KEY":             "top-secret",
		"GT_KEY":                       "ignored",
		"TIME_ZONE":                    "America/New_York",
		"TZ":                           "UTC",
		"ENABLE_UI":                    "false",
		"GT_FORWARD_PROXY_ENABLED":     "false",
		"GT_FORWARD_PROXY_LAN_NO_AUTH": "false",
		"GT_LOCAL_AGENT":               "false",
	}
	cfg2 := LoadHubConfig(func(k string) string { return env[k] })
	if cfg2.Host != "127.0.0.1" || cfg2.Port != 9090 || cfg2.AdminSecretKey != "top-secret" || cfg2.TimeZone != "America/New_York" || cfg2.EnableUI || cfg2.ForwardProxyEnabled || cfg2.ForwardProxyLanNoAuth || cfg2.LocalAgentEnabled {
		t.Fatalf("unexpected env config: %+v", cfg2)
	}

	// Whitespace GT_KEY falls back to gt-hub; invalid timezone falls back to Asia/Shanghai
	env3 := map[string]string{
		"GT_KEY":    "   ",
		"TIME_ZONE": "Invalid/Zone_Name",
		"TZ":        "local",
	}
	cfg3 := LoadHubConfig(func(k string) string { return env3[k] })
	if cfg3.AdminSecretKey != "gt-hub" {
		t.Fatalf("whitespace GT_KEY gave %q, want gt-hub", cfg3.AdminSecretKey)
	}
	if cfg3.TimeZone != "Asia/Shanghai" {
		t.Fatalf("invalid TZ gave %q, want Asia/Shanghai", cfg3.TimeZone)
	}
}

func TestConfigStoreLoadPreservesCorruptFileAndSaveAtomic0600(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if err := os.WriteFile(store.ConfigFile(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); err == nil {
		t.Fatal("expected error on corrupt config.json")
	}
	raw, err := os.ReadFile(store.ConfigFile())
	if err != nil || string(raw) != "{corrupt" {
		t.Fatalf("corrupt file was overwritten: %q (%v)", string(raw), err)
	}

	dir2 := t.TempDir()
	store2 := NewStore(dir2)
	if err := store2.Save(map[string]any{"machineId": "abc123"}); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(store2.ConfigFile())
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("config mode = %o, want 0600", st.Mode().Perm())
		}
	}
	entries, err := os.ReadDir(dir2)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected only config.json, got %+v (%v)", entries, err)
	}
}
