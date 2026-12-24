package agent

import (
	"os"
	"runtime"
	"strings"
)

type PtyProcess interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Resize(cols, rows int) error
	CloseStdin() error
	Wait() (int, error)
	Kill(sig string) error
	PID() int
}

type SpawnOptions struct {
	Command        string
	Shell          string
	Cwd            string
	Env            []string
	Cols           int
	Rows           int
	TTY            bool
	RawBinaryStdin bool
}

func ClampTermSize(cols, rows int) (int, int) {
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	if cols < 10 {
		cols = 10
	} else if cols > 500 {
		cols = 500
	}
	if rows < 5 {
		rows = 5
	} else if rows > 200 {
		rows = 200
	}
	return cols, rows
}

func isInteractiveWindowsShell(trimmed, effectiveShell string) bool {
	if trimmed == "" {
		return true
	}
	lowerCmd := strings.ToLower(trimmed)
	lowerShell := strings.ToLower(strings.Trim(strings.TrimSpace(effectiveShell), `"`))
	if lowerCmd == lowerShell {
		return true
	}
	switch lowerCmd {
	case "cmd", "cmd.exe", "powershell", "powershell.exe", "pwsh", "pwsh.exe":
		return true
	}
	return false
}

func quoteWindowsShellPath(shell string) string {
	s := strings.TrimSpace(shell)
	if s == "" {
		return "cmd.exe"
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		return s
	}
	if strings.ContainsAny(s, " \t") {
		return `"` + s + `"`
	}
	return s
}

func buildWindowsShellCmdLine(shell, command string) string {
	trimmed := strings.TrimSpace(command)
	quotedShell := quoteWindowsShellPath(shell)
	if isInteractiveWindowsShell(trimmed, shell) {
		return quotedShell
	}
	if strings.Contains(strings.ToLower(shell), "powershell") || strings.Contains(strings.ToLower(shell), "pwsh") {
		return quotedShell + " -Command " + command
	}
	return quotedShell + ` /s /c "` + command + `"`
}

func buildShellCmdAndArgs(command, shell string) (string, []string) {
	return buildShellCmdAndArgsForOS(command, shell, runtime.GOOS)
}

func buildShellCmdAndArgsForOS(command, shell, goos string) (string, []string) {
	trimmed := strings.TrimSpace(command)
	effectiveShell := DefaultShell(shell)
	if goos == "windows" {
		if isInteractiveWindowsShell(trimmed, effectiveShell) {
			return effectiveShell, nil
		}
		lowerShell := strings.ToLower(effectiveShell)
		if strings.Contains(lowerShell, "powershell") || strings.Contains(lowerShell, "pwsh") {
			return effectiveShell, []string{"-Command", command}
		}
		return effectiveShell, []string{"/s", "/c", command}
	}

	switch trimmed {
	case "bash", "sh", "zsh",
		"/bin/bash", "/bin/sh", "/bin/zsh",
		"/usr/bin/bash", "/usr/bin/sh", "/usr/bin/zsh":
		return trimmed, []string{"-i"}
	}
	if trimmed == "" {
		return effectiveShell, []string{"-i"}
	}
	return effectiveShell, []string{"-c", command}
}

func buildProcessEnv(override []string) []string {
	if len(override) > 0 {
		return override
	}
	base := os.Environ()
	out := make([]string, 0, len(base)+4)
	hasTerm := false
	hasColorTerm := false
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch k {
		case "TMUX", "TMUX_PANE", "STY", "WINDOW", "TERM_SESSION_ID":
			continue
		case "TERM":
			hasTerm = true
		case "COLORTERM":
			hasColorTerm = true
		}
		out = append(out, entry)
	}
	if !hasTerm {
		out = append(out, "TERM=xterm-256color")
	}
	if !hasColorTerm {
		out = append(out, "COLORTERM=truecolor")
	}
	return out
}

func exitCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	type exitCoder interface {
		ExitCode() int
	}
	if ec, ok := err.(exitCoder); ok {
		code := ec.ExitCode()
		if code >= 0 {
			return code
		}
		return 130
	}
	return 1
}
