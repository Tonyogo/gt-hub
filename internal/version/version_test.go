package version

import (
	"runtime"
	"testing"
)

func TestGetAndFormatShort(t *testing.T) {
	origV, origC, origT := Version, GitCommit, BuildTime
	t.Cleanup(func() { Version, GitCommit, BuildTime = origV, origC, origT })

	Version, GitCommit, BuildTime = "1.3.2", "abc1234", "2026-12-23T00:00:00Z"
	info := Get()
	if info.Version != "1.3.2" || info.GitCommit != "abc1234" || info.BuildTime != "2026-12-23T00:00:00Z" {
		t.Fatalf("unexpected info: %+v", info)
	}
	wantPlatform := runtime.GOOS + "/" + runtime.GOARCH
	if info.Platform != wantPlatform {
		t.Fatalf("platform = %q, want %q", info.Platform, wantPlatform)
	}
	want := "gt version 1.3.2 (commit: abc1234, built: 2026-12-23T00:00:00Z, " + wantPlatform + ")"
	if got := FormatShort(info); got != want {
		t.Fatalf("FormatShort() = %q, want %q", got, want)
	}
}
