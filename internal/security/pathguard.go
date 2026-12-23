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

func IsSubpath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func ResolveRealPath(target string) string {
	resolved, err := filepath.Abs(target)
	if err != nil {
		resolved = filepath.Clean(target)
	}

	realTarget := resolved
	current := resolved
	for depth := 0; depth < 20; depth++ {
		info, err := os.Lstat(current)
		if err != nil {
			break
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(current)
			if err != nil {
				break
			}
			if !filepath.IsAbs(linkTarget) {
				linkTarget = filepath.Join(filepath.Dir(current), linkTarget)
			}
			current = filepath.Clean(linkTarget)
			realTarget = current
		} else {
			break
		}
	}

	if evaled, err := filepath.EvalSymlinks(realTarget); err == nil {
		return evaled
	}

	// Walk up parents until an existing ancestor is found, resolve symlinks on it, and rejoin tail.
	parent := filepath.Dir(realTarget)
	for parent != "" {
		if _, err := os.Lstat(parent); err == nil {
			if realParent, err := filepath.EvalSymlinks(parent); err == nil {
				if rel, err := filepath.Rel(parent, realTarget); err == nil {
					return filepath.Join(realParent, rel)
				}
			}
			break
		}
		next := filepath.Dir(parent)
		if next == parent {
			break
		}
		parent = next
	}

	return realTarget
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
	realTarget := ResolveRealPath(resolved)

	pathsToCheck := []string{resolved, realTarget}

	protectedConfigDirs := []string{}
	if home != "" {
		protectedConfigDirs = append(protectedConfigDirs, filepath.Join(home, ".gt"))
	}
	if custom := strings.TrimSpace(os.Getenv("GT_CONFIG_DIR")); custom != "" {
		absCustom, err := filepath.Abs(custom)
		if err != nil {
			absCustom = filepath.Clean(custom)
		}
		protectedConfigDirs = append(protectedConfigDirs, absCustom)
		if realCustom, err := filepath.EvalSymlinks(absCustom); err == nil {
			protectedConfigDirs = append(protectedConfigDirs, realCustom)
		}
	}

	for _, checkPath := range pathsToCheck {
		if home != "" {
			sshDir := filepath.Join(home, ".ssh")
			if IsSubpath(sshDir, checkPath) || checkPath == sshDir {
				return PathCheckResult{Allowed: false, Reason: "Access to sensitive SSH credentials directory is restricted"}
			}
			gpgDir := filepath.Join(home, ".gnupg")
			if IsSubpath(gpgDir, checkPath) || checkPath == gpgDir {
				return PathCheckResult{Allowed: false, Reason: "Access to sensitive GPG credentials directory is restricted"}
			}
		}

		for _, dir := range protectedConfigDirs {
			if checkPath == filepath.Join(dir, "agent.json") || checkPath == filepath.Join(dir, "config.json") {
				return PathCheckResult{Allowed: false, Reason: "Modification or inspection of agent credentials is restricted"}
			}
		}

		if runtime.GOOS != "windows" {
			for _, f := range []string{"/etc/shadow", "/etc/gshadow", "/etc/sudoers"} {
				if checkPath == f {
					return PathCheckResult{Allowed: false, Reason: fmt.Sprintf("Access to system sensitive file %s is restricted", f)}
				}
			}
			if strings.HasPrefix(checkPath, "/etc/sudoers.d") || strings.HasPrefix(checkPath, "/etc/pam.d") {
				return PathCheckResult{Allowed: false, Reason: "Access to sudoers or PAM configuration is restricted"}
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
		realWorkspace := ResolveRealPath(resolvedWorkspace)
		if !IsSubpath(realWorkspace, realTarget) {
			return PathCheckResult{
				Allowed: false,
				Reason:  fmt.Sprintf("Path %q is outside workspace %q", resolved, resolvedWorkspace),
			}
		}
	}

	return PathCheckResult{Allowed: true}
}
