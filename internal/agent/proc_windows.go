//go:build windows

package agent

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

const (
	createNewProcessGroup = 0x00000200
	detachedProcess       = 0x00000008
	processQueryLimited   = 0x1000
	stillActiveExitCode   = 259
)

func DefaultShell(override string) string {
	if strings.TrimSpace(override) != "" {
		return override
	}
	if comspec := strings.TrimSpace(os.Getenv("COMSPEC")); comspec != "" {
		return comspec
	}
	return "powershell.exe"
}

func SetDetachedProcessAttr(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup | detachedProcess
}

func SetChildProcessAttr(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// Keep redirected stdin/stdout/stderr pipes working cleanly under cmd.exe
	// without DETACHED_PROCESS while isolating the child in its own process group.
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
	cmd.SysProcAttr.HideWindow = true
}

func KillProcessTree(pid int, sig string) error {
	if pid <= 0 {
		return nil
	}
	cmd := exec.Command("taskkill", "/pid", strconv.Itoa(pid), "/T", "/F")
	return cmd.Run()
}

func IsPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(processQueryLimited, false, uint32(pid))
	if err != nil {
		return err == syscall.ERROR_ACCESS_DENIED
	}
	defer syscall.CloseHandle(h)

	var exitCode uint32
	if err := syscall.GetExitCodeProcess(h, &exitCode); err != nil {
		return false
	}
	return exitCode == stillActiveExitCode
}

func newShellCmd(shell, command string) *exec.Cmd {
	effectiveShell := DefaultShell(shell)
	if strings.Contains(strings.ToLower(effectiveShell), "powershell") {
		return exec.Command(effectiveShell, "-Command", command)
	}
	cmd := exec.Command(effectiveShell)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: effectiveShell + ` /s /c "` + command + `"`,
	}
	return cmd
}

func IgnoreSIGHUP() {}
