package security

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type PermissionMode string

const (
	PermissionDefault PermissionMode = "default"
	PermissionBypass  PermissionMode = "bypass"
)

type PathCheckResult struct {
	Allowed bool
	Reason  string
}

func normalizeForCompare(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func IsSubpath(parent, child string) bool {
	p := normalizeForCompare(parent)
	c := normalizeForCompare(child)
	rel, err := filepath.Rel(p, c)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func resolveRealPathStrict(target string) (string, bool) {
	resolved, err := filepath.Abs(target)
	if err != nil {
		resolved = filepath.Clean(target)
	}

	realTarget := resolved
	current := resolved
	const maxHops = 20
	for depth := 0; depth < maxHops; depth++ {
		info, err := os.Lstat(current)
		if err != nil {
			break
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(current)
			if err != nil {
				return current, false
			}
			if !filepath.IsAbs(linkTarget) {
				linkTarget = filepath.Join(filepath.Dir(current), linkTarget)
			}
			current = filepath.Clean(linkTarget)
			realTarget = current
			if depth == maxHops-1 {
				if nextInfo, lerr := os.Lstat(current); lerr == nil && nextInfo.Mode()&os.ModeSymlink != 0 {
					return current, false
				}
			}
		} else {
			break
		}
	}

	if evaled, err := filepath.EvalSymlinks(realTarget); err == nil {
		return evaled, true
	} else if _, lerr := os.Lstat(realTarget); lerr == nil {
		// Target exists but EvalSymlinks failed (e.g., symlink loop or dangling link).
		return realTarget, false
	}

	// Walk up parents until an existing ancestor is found, resolve symlinks on it, and rejoin tail.
	parent := filepath.Dir(realTarget)
	for parent != "" {
		if _, err := os.Lstat(parent); err == nil {
			if realParent, err := filepath.EvalSymlinks(parent); err == nil {
				if rel, err := filepath.Rel(parent, realTarget); err == nil {
					return filepath.Join(realParent, rel), true
				}
			}
			return realTarget, false
		}
		next := filepath.Dir(parent)
		if next == parent {
			break
		}
		parent = next
	}

	return realTarget, true
}

func ResolveRealPath(target string) string {
	p, _ := resolveRealPathStrict(target)
	return p
}

func addPathWithReal(dirs []string, p string) []string {
	dirs = append(dirs, p)
	if rp := ResolveRealPath(p); rp != p {
		dirs = append(dirs, rp)
	}
	return dirs
}

func CheckPathPermission(targetPath string, mode PermissionMode, workspace string) PathCheckResult {
	if mode == PermissionBypass {
		return PathCheckResult{Allowed: true}
	}

	resolved, err := filepath.Abs(targetPath)
	if err != nil {
		resolved = filepath.Clean(targetPath)
	}
	home, _ := os.UserHomeDir()
	realTarget, ok := resolveRealPathStrict(resolved)
	if !ok {
		return PathCheckResult{Allowed: false, Reason: "Unable to safely resolve symlink target"}
	}

	pathsToCheck := []string{resolved, realTarget}

	var sshDirs, gpgDirs, protectedConfigDirs []string
	if home != "" {
		sshDirs = addPathWithReal(sshDirs, filepath.Join(home, ".ssh"))
		gpgDirs = addPathWithReal(gpgDirs, filepath.Join(home, ".gnupg"))
		protectedConfigDirs = addPathWithReal(protectedConfigDirs, filepath.Join(home, ".gt"))
	}
	if custom := strings.TrimSpace(os.Getenv("GT_CONFIG_DIR")); custom != "" {
		absCustom, err := filepath.Abs(custom)
		if err != nil {
			absCustom = filepath.Clean(custom)
		}
		protectedConfigDirs = addPathWithReal(protectedConfigDirs, absCustom)
	}

	var sysFiles, sysDirs []string
	if runtime.GOOS != "windows" {
		for _, f := range []string{"/etc/shadow", "/etc/gshadow", "/etc/sudoers"} {
			sysFiles = addPathWithReal(sysFiles, f)
		}
		for _, d := range []string{"/etc/sudoers.d", "/etc/pam.d"} {
			sysDirs = addPathWithReal(sysDirs, d)
		}
	}

	for _, checkPath := range pathsToCheck {
		normCheck := normalizeForCompare(checkPath)
		for _, sshDir := range sshDirs {
			if IsSubpath(sshDir, checkPath) || normCheck == normalizeForCompare(sshDir) {
				return PathCheckResult{Allowed: false, Reason: "Access to sensitive SSH credentials directory is restricted"}
			}
		}
		for _, gpgDir := range gpgDirs {
			if IsSubpath(gpgDir, checkPath) || normCheck == normalizeForCompare(gpgDir) {
				return PathCheckResult{Allowed: false, Reason: "Access to sensitive GPG credentials directory is restricted"}
			}
		}

		for _, dir := range protectedConfigDirs {
			if normCheck == normalizeForCompare(filepath.Join(dir, "agent.json")) || normCheck == normalizeForCompare(filepath.Join(dir, "config.json")) {
				return PathCheckResult{Allowed: false, Reason: "Modification or inspection of agent credentials is restricted"}
			}
		}

		if runtime.GOOS != "windows" {
			for _, f := range sysFiles {
				if normCheck == normalizeForCompare(f) {
					return PathCheckResult{Allowed: false, Reason: fmt.Sprintf("Access to system sensitive file %s is restricted", f)}
				}
			}
			for _, d := range sysDirs {
				if IsSubpath(d, checkPath) || normCheck == normalizeForCompare(d) {
					return PathCheckResult{Allowed: false, Reason: "Access to sudoers or PAM configuration is restricted"}
				}
			}
		} else {
			lower := strings.ToLower(checkPath)
			if strings.Contains(lower, `\system32\config\sam`) || strings.Contains(lower, `\system32\config\system`) {
				return PathCheckResult{Allowed: false, Reason: "Access to Windows system security accounts manager is restricted"}
			}
		}
	}

	if workspace != "" {
		resolvedWorkspace, err := filepath.Abs(workspace)
		if err != nil {
			resolvedWorkspace = filepath.Clean(workspace)
		}
		realWorkspace, wsOK := resolveRealPathStrict(resolvedWorkspace)
		if !wsOK {
			return PathCheckResult{Allowed: false, Reason: "Unable to safely resolve workspace path"}
		}
		if !IsSubpath(realWorkspace, realTarget) {
			return PathCheckResult{
				Allowed: false,
				Reason:  fmt.Sprintf("Path %q is outside workspace %q", resolved, resolvedWorkspace),
			}
		}
	}

	return PathCheckResult{Allowed: true}
}
