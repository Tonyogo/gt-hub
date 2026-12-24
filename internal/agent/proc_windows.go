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
	synchronizeAccess     = 0x00100000
	stillActiveExitCode   = 259
	ctrlBreakEvent        = 1
)

var (
	kernel32DLL                  = syscall.NewLazyDLL("kernel32.dll")
	procGenerateConsoleCtrlEvent = kernel32DLL.NewProc("GenerateConsoleCtrlEvent")

	generateConsoleCtrlEventFn = func(event, groupID uint32) error {
		r1, _, err := procGenerateConsoleCtrlEvent.Call(uintptr(event), uintptr(groupID))
		if r1 == 0 {
			if err != nil && err != syscall.Errno(0) {
				return err
			}
			return syscall.EINVAL
		}
		return nil
	}
	runTaskkillFn = func(pid int) error {
		return buildTaskkillCmd(pid).Run()
	}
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

func buildTaskkillCmd(pid int) *exec.Cmd {
	cmd := exec.Command("taskkill", "/pid", strconv.Itoa(pid), "/T", "/F")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd
}

func KillProcessTree(pid int, sig string) error {
	if pid <= 0 {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(sig), "SIGINT") {
		return generateConsoleCtrlEventFn(ctrlBreakEvent, uint32(pid))
	}
	return runTaskkillFn(pid)
}

func IsPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(synchronizeAccess|processQueryLimited, false, uint32(pid))
	if err == nil {
		defer syscall.CloseHandle(h)
		event, werr := syscall.WaitForSingleObject(h, 0)
		if werr == nil {
			return event == syscall.WAIT_TIMEOUT
		}
		var exitCode uint32
		if gerr := syscall.GetExitCodeProcess(h, &exitCode); gerr != nil {
			return false
		}
		return exitCode == stillActiveExitCode
	}
	if err == syscall.ERROR_ACCESS_DENIED {
		return true
	}
	h, err = syscall.OpenProcess(processQueryLimited, false, uint32(pid))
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
	trimmed := strings.TrimSpace(command)
	lowerShell := strings.ToLower(effectiveShell)
	if isInteractiveWindowsShell(trimmed, effectiveShell) {
		return exec.Command(effectiveShell)
	}
	if strings.Contains(lowerShell, "powershell") || strings.Contains(lowerShell, "pwsh") {
		return exec.Command(effectiveShell, "-Command", command)
	}
	cmd := exec.Command(effectiveShell)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: buildWindowsShellCmdLine(effectiveShell, command),
	}
	return cmd
}

func IgnoreSIGHUP() {}
