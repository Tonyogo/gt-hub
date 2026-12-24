//go:build windows

package agent

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aymanbagabas/go-pty"
)

const conptyPostExitDrainGrace = 100 * time.Millisecond

type windowsPtyProcess struct {
	ptyDev  pty.Pty
	cmd     *pty.Cmd
	doneCh  chan struct{}
	closeCh chan struct{}

	waitOnce sync.Once
	waitCode int
	waitErr  error

	mu        sync.Mutex
	closed    bool
	closeDone chan struct{}
	closeErr  error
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
		ptyDev:  dev,
		cmd:     cmd,
		doneCh:  make(chan struct{}),
		closeCh: make(chan struct{}),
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

		// ConPTY's conhost keeps outPipe open even after the child exits until
		// ClosePseudoConsole is called. Allow a short grace period so trailing
		// output flushes to outPipe before closing p.ptyDev.
		timer := time.NewTimer(conptyPostExitDrainGrace)
		select {
		case <-timer.C:
		case <-p.closeCh:
		}
		timer.Stop()
		_ = p.closeDev()
	}()

	return p, "conpty", nil
}

func (p *windowsPtyProcess) closeDev() error {
	p.mu.Lock()
	if p.closed {
		done := p.closeDone
		p.mu.Unlock()
		if done != nil {
			<-done
		}
		p.mu.Lock()
		err := p.closeErr
		p.mu.Unlock()
		return err
	}
	p.closed = true
	close(p.closeCh)
	done := make(chan struct{})
	p.closeDone = done
	dev := p.ptyDev
	p.mu.Unlock()

	var err error
	if dev != nil {
		err = dev.Close()
	}

	p.mu.Lock()
	p.closeErr = err
	p.mu.Unlock()
	close(done)
	return err
}

func (p *windowsPtyProcess) isClosed() bool {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	return closed
}

func (p *windowsPtyProcess) Read(b []byte) (int, error) {
	n, err := p.ptyDev.Read(b)
	if err != nil && (p.isClosed() || errors.Is(err, os.ErrClosed)) {
		return n, io.EOF
	}
	return n, err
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
	_ = p.closeDev()
	return p.waitCode, p.waitErr
}

func (p *windowsPtyProcess) Kill(sig string) error {
	upper := strings.ToUpper(strings.TrimSpace(sig))
	if upper == "SIGINT" {
		_, err := p.ptyDev.Write([]byte{0x03})
		return err
	}
	pid := p.PID()
	_ = p.closeDev()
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
