package security

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSafeCompareSecret(t *testing.T) {
	if !SafeCompareSecret("anything", "") {
		t.Fatal("empty expected should disable auth and return true")
	}
	if !SafeCompareSecret("secret123", "secret123") {
		t.Fatal("identical secrets should return true")
	}
	if SafeCompareSecret("short", "much-longer-secret") {
		t.Fatal("differing lengths should return false")
	}
	if SafeCompareSecret("secret123", "secret124") {
		t.Fatal("mismatched secrets should return false")
	}
}

func TestExtractAdminKeyFromRequest(t *testing.T) {
	if got := ExtractAdminKeyFromRequest(nil); got != "" {
		t.Fatalf("nil request = %q, want empty", got)
	}

	// x-admin-key beats Authorization and query params
	req1 := httptest.NewRequest(http.MethodGet, "/api/hosts?admin_key=q1&x-admin-key=q2&key=q3", nil)
	req1.Header.Set("x-admin-key", "  hdr-key  ")
	req1.Header.Set("Authorization", "Bearer bearer-key")
	if got := ExtractAdminKeyFromRequest(req1); got != "hdr-key" {
		t.Fatalf("precedence 1 = %q, want hdr-key", got)
	}

	// Case-insensitive Bearer beats query params
	req2 := httptest.NewRequest(http.MethodGet, "/api/hosts?admin_key=q1", nil)
	req2.Header.Set("Authorization", "bearer   tok-abc  ")
	if got := ExtractAdminKeyFromRequest(req2); got != "tok-abc" {
		t.Fatalf("precedence 2 = %q, want tok-abc", got)
	}

	// Query param precedence: admin_key > x-admin-key > key
	req3 := httptest.NewRequest(http.MethodGet, "/api/hosts?key=q3&x-admin-key=q2&admin_key=%20q1%20", nil)
	if got := ExtractAdminKeyFromRequest(req3); got != "q1" {
		t.Fatalf("precedence 3 = %q, want q1", got)
	}

	req4 := httptest.NewRequest(http.MethodGet, "/api/hosts?key=q3&x-admin-key=q2", nil)
	if got := ExtractAdminKeyFromRequest(req4); got != "q2" {
		t.Fatalf("precedence 4 = %q, want q2", got)
	}

	req5 := httptest.NewRequest(http.MethodGet, "/api/hosts?key=q3", nil)
	if got := ExtractAdminKeyFromRequest(req5); got != "q3" {
		t.Fatalf("precedence 5 = %q, want q3", got)
	}
}

func TestProxySessionToken(t *testing.T) {
	now := time.Now()
	tok := CreateProxySessionToken("my-secret", time.Minute)
	if !VerifyProxySessionToken(tok, "my-secret", now) {
		t.Fatal("valid token failed verification")
	}
	if VerifyProxySessionToken(tok, "wrong-secret", now) {
		t.Fatal("wrong secret should fail")
	}
	if VerifyProxySessionToken(tok, "my-secret", now.Add(2*time.Minute)) {
		t.Fatal("expired token should fail")
	}
	parts := strings.Split(tok, ".")
	tamperedNonce := parts[0] + ".0000000000000000." + parts[2]
	if VerifyProxySessionToken(tamperedNonce, "my-secret", now) {
		t.Fatal("tampered nonce should fail")
	}
	tamperedSig := parts[0] + "." + parts[1] + ".deadbeef"
	if VerifyProxySessionToken(tamperedSig, "my-secret", now) {
		t.Fatal("tampered sig should fail")
	}
}

func TestCheckPathPermission(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	// Bypass mode allows sensitive paths
	if res := CheckPathPermission(filepath.Join(home, ".ssh", "id_rsa"), PermissionBypass, ""); !res.Allowed {
		t.Fatalf("bypass should allow ~/.ssh/id_rsa, got %+v", res)
	}

	// Default mode denies sensitive paths
	deniedPaths := []string{
		filepath.Join(home, ".ssh", "id_rsa"),
		filepath.Join(home, ".gnupg", "secring.gpg"),
		filepath.Join(home, ".gt", "config.json"),
		filepath.Join(home, ".gt", "agent.json"),
	}
	if runtime.GOOS != "windows" {
		deniedPaths = append(deniedPaths, "/etc/shadow", "/etc/sudoers.d/custom")
	}
	for _, p := range deniedPaths {
		if res := CheckPathPermission(p, PermissionDefault, ""); res.Allowed {
			t.Fatalf("expected denial for %q", p)
		}
	}

	// GT_CONFIG_DIR protection
	customCfgDir := t.TempDir()
	t.Setenv("GT_CONFIG_DIR", customCfgDir)
	if res := CheckPathPermission(filepath.Join(customCfgDir, "config.json"), PermissionDefault, ""); res.Allowed {
		t.Fatal("expected denial for $GT_CONFIG_DIR/config.json")
	}

	// Workspace containment & symlink escapes
	base := t.TempDir()
	workspace := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	allowedFile := filepath.Join(workspace, "ok.txt")
	if err := os.WriteFile(allowedFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := CheckPathPermission(allowedFile, PermissionDefault, workspace); !res.Allowed {
		t.Fatalf("expected allowed file in workspace, got %+v", res)
	}

	if runtime.GOOS != "windows" {
		// Symlink inside workspace -> ~/.ssh/id_rsa
		sshLink := filepath.Join(workspace, "ssh_link")
		_ = os.Symlink(filepath.Join(home, ".ssh", "id_rsa"), sshLink)
		if res := CheckPathPermission(sshLink, PermissionDefault, workspace); res.Allowed {
			t.Fatal("symlink to ~/.ssh/id_rsa should be denied")
		}

		// Symlink inside workspace -> outside dir
		outLink := filepath.Join(workspace, "out_link")
		if err := os.Symlink(outside, outLink); err == nil {
			if res := CheckPathPermission(outLink, PermissionDefault, workspace); res.Allowed {
				t.Fatal("symlink outside workspace should be denied")
			}
			// Non-existent leaf under symlinked parent pointing outside workspace
			nonExistentLeaf := filepath.Join(outLink, "newsubdir", "secret.txt")
			if res := CheckPathPermission(nonExistentLeaf, PermissionDefault, workspace); res.Allowed {
				t.Fatal("non-existent leaf under escaping symlink parent should be denied")
			}
		}
	}
}

func TestPathGuardSymlinkHomeCaseAndLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix symlink test")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	aliasDir := t.TempDir()
	homeAlias := filepath.Join(aliasDir, "home_alias")
	if err := os.Symlink(home, homeAlias); err != nil {
		t.Fatal(err)
	}
	if res := CheckPathPermission(filepath.Join(homeAlias, ".ssh", "id_rsa"), PermissionDefault, ""); res.Allowed {
		t.Fatal("symlinked HOME alias to .ssh/id_rsa must be denied")
	}

	if runtime.GOOS == "darwin" {
		if res := CheckPathPermission(filepath.Join(home, ".SSH", "new_key"), PermissionDefault, ""); res.Allowed {
			t.Fatal("case-folded ~/.SSH/new_key must be denied on darwin")
		}
		if res := CheckPathPermission(filepath.Join(home, ".GT", "config.json"), PermissionDefault, ""); res.Allowed {
			t.Fatal("case-folded ~/.GT/config.json must be denied on darwin")
		}
	}

	// 25-hop symlink chain must fail closed
	chainDir := t.TempDir()
	target := filepath.Join(chainDir, "leaf.txt")
	if err := os.WriteFile(target, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := target
	for i := 0; i < 25; i++ {
		next := filepath.Join(chainDir, "link_"+strings.Repeat("a", i+1))
		if err := os.Symlink(prev, next); err != nil {
			t.Fatal(err)
		}
		prev = next
	}
	if res := CheckPathPermission(prev, PermissionDefault, chainDir); res.Allowed {
		t.Fatal("25-hop symlink chain must fail closed")
	}
}
