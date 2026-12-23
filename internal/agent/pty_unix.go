//go:build !windows

package agent

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
)

type unixPtyProcess struct {
	cmd    *exec.Cmd
	ptmx   *os.File
	doneCh chan struct{}

	waitOnce sync.Once
	waitCode int
	waitErr  error

	mu        sync.Mutex
	exited    bool
	closed    bool
	killTimer *time.Timer
}

func SpawnPTY(opts SpawnOptions) (PtyProcess, string, error) {
	if !opts.TTY {
		p, err := SpawnPipe(opts)
		return p, "pipe", err
	}
	cols, rows := ClampTermSize(opts.Cols, opts.Rows)
	prog, args := buildShellCmdAndArgs(opts.Command, opts.Shell)

	cmd := exec.Command(prog, args...)
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	cmd.Env = buildProcessEnv(opts.Env)

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: uint16(cols),
		Rows: uint16(rows),
	})
	if err != nil {
		p, pipeErr := SpawnPipe(opts)
		if pipeErr == nil {
			return p, "pipe", nil
		}
		return nil, "", err
	}

	p := &unixPtyProcess{
		cmd:    cmd,
		ptmx:   ptmx,
		doneCh: make(chan struct{}),
	}

	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.exited = true
		if p.killTimer != nil {
			p.killTimer.Stop()
			p.killTimer = nil
		}
		p.mu.Unlock()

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

	return p, "pty", nil
}

func (p *unixPtyProcess) Read(b []byte) (int, error) {
	return p.ptmx.Read(b)
}

func (p *unixPtyProcess) Write(b []byte) (int, error) {
	return p.ptmx.Write(b)
}

func (p *unixPtyProcess) Resize(cols, rows int) error {
	c, r := ClampTermSize(cols, rows)
	return pty.Setsize(p.ptmx, &pty.Winsize{
		Cols: uint16(c),
		Rows: uint16(r),
	})
}

func (p *unixPtyProcess) CloseStdin() error {
	_, err := p.ptmx.Write([]byte{0x04})
	return err
}

func (p *unixPtyProcess) Wait() (int, error) {
	code := 0
	<-p.doneCh
	code = p.waitCode
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		_ = p.ptmx.Close()
	}
	p.mu.Unlock()
	return code, p.waitErr
}

func (p *unixPtyProcess) Kill(sig string) error {
	pid := p.PID()
	upper := strings.ToUpper(strings.TrimSpace(sig))
	if upper == "SIGINT" {
		if pid > 0 {
			return KillProcessTree(pid, "SIGINT")
		}
		return nil
	}
	if pid <= 0 {
		return nil
	}
	if upper == "" {
		upper = "SIGHUP"
	} else if upper == "SIGTERM" {
		upper = "SIGHUP"
	}
	err := KillProcessTree(pid, upper)
	if upper != "SIGKILL" {
		p.mu.Lock()
		if !p.exited {
			if p.killTimer != nil {
				p.killTimer.Stop()
			}
			p.killTimer = time.AfterFunc(time.Second, func() {
				p.mu.Lock()
				exited := p.exited
				p.mu.Unlock()
				if !exited {
					_ = KillProcessTree(pid, "SIGKILL")
				}
			})
		}
		p.mu.Unlock()
	}
	return err
}

func (p *unixPtyProcess) PID() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}
