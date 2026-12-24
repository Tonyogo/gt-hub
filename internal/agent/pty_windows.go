//go:build windows

package agent

import (
	"errors"
	"os/exec"
	"strings"
	"sync"
	"syscall"

	"github.com/aymanbagabas/go-pty"
)

type windowsPtyProcess struct {
	ptyDev pty.Pty
	cmd    *pty.Cmd
	doneCh chan struct{}

	waitOnce sync.Once
	waitCode int
	waitErr  error

	mu     sync.Mutex
	closed bool
}

func SpawnPTY(opts SpawnOptions) (PtyProcess, string, error) {
	if !opts.TTY {
		p, err := SpawnPipe(opts)
		return p, "pipe", err
	}
	cols, rows := ClampTermSize(opts.Cols, opts.Rows)
	prog, args := buildShellCmdAndArgs(opts.Command, opts.Shell)

	dev, err := pty.New()
	if err != nil {
		p, pipeErr := SpawnPipe(opts)
		if pipeErr == nil {
			return p, "pipe", nil
		}
		return nil, "", err
	}
	_ = dev.Resize(cols, rows)

	cmd := dev.Command(prog, args...)
	lowerProg := strings.ToLower(prog)
	if !strings.Contains(lowerProg, "powershell") && !strings.Contains(lowerProg, "pwsh") {
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CmdLine: buildWindowsShellCmdLine(prog, opts.Command),
		}
	}
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	cmd.Env = buildProcessEnv(opts.Env)

	if err := cmd.Start(); err != nil {
		_ = dev.Close()
		p, pipeErr := SpawnPipe(opts)
		if pipeErr == nil {
			return p, "pipe", nil
		}
		return nil, "", err
	}

	p := &windowsPtyProcess{
		ptyDev: dev,
		cmd:    cmd,
		doneCh: make(chan struct{}),
	}

	go func() {
		err := cmd.Wait()
		p.waitOnce.Do(func() {
			p.waitCode = exitCodeFromError(err)
			if err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					p.waitErr = err
				}
			}
			close(p.doneCh)
		})
	}()

	return p, "conpty", nil
}

func (p *windowsPtyProcess) Read(b []byte) (int, error) {
	return p.ptyDev.Read(b)
}

func (p *windowsPtyProcess) Write(b []byte) (int, error) {
	return p.ptyDev.Write(b)
}

func (p *windowsPtyProcess) Resize(cols, rows int) error {
	c, r := ClampTermSize(cols, rows)
	return p.ptyDev.Resize(c, r)
}

func (p *windowsPtyProcess) CloseStdin() error {
	_, err := p.ptyDev.Write([]byte{0x04})
	return err
}

func (p *windowsPtyProcess) Wait() (int, error) {
	<-p.doneCh
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		_ = p.ptyDev.Close()
	}
	p.mu.Unlock()
	return p.waitCode, p.waitErr
}

func (p *windowsPtyProcess) Kill(sig string) error {
	upper := strings.ToUpper(strings.TrimSpace(sig))
	if upper == "SIGINT" {
		_, err := p.ptyDev.Write([]byte{0x03})
		return err
	}
	pid := p.PID()
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		_ = p.ptyDev.Close()
	}
	p.mu.Unlock()
	if pid > 0 {
		return KillProcessTree(pid, sig)
	}
	return nil
}

func (p *windowsPtyProcess) PID() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}
