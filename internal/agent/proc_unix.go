//go:build !windows

package agent

import (
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
)

func DefaultShell(override string) string {
	if strings.TrimSpace(override) != "" {
		return override
	}
	if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" {
		if _, err := os.Stat(sh); err == nil {
			return sh
		}
	}
	for _, cand := range []string{"/bin/bash", "/usr/bin/bash", "/bin/sh"} {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "/bin/sh"
}

func SetDetachedProcessAttr(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}

func SetChildProcessAttr(cmd *exec.Cmd) {
	SetDetachedProcessAttr(cmd)
}

func parseUnixSignal(sig string) syscall.Signal {
	switch strings.ToUpper(strings.TrimSpace(sig)) {
	case "", "SIGTERM":
		return syscall.SIGTERM
	case "SIGKILL", "KILL":
		return syscall.SIGKILL
	case "SIGINT", "INT":
		return syscall.SIGINT
	case "SIGHUP", "HUP":
		return syscall.SIGHUP
	case "SIGQUIT", "QUIT":
		return syscall.SIGQUIT
	default:
		return syscall.SIGTERM
	}
}

func KillProcessTree(pid int, sig string) error {
	if pid <= 0 {
		return nil
	}
	s := parseUnixSignal(sig)
	if err := syscall.Kill(-pid, s); err == nil {
		return nil
	}
	return syscall.Kill(pid, s)
}

func IsPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return err == syscall.EPERM
}

func newShellCmd(shell, command string) *exec.Cmd {
	prog, args := buildShellCmdAndArgs(command, shell)
	return exec.Command(prog, args...)
}

func IgnoreSIGHUP() {
	signal.Ignore(syscall.SIGHUP)
}
