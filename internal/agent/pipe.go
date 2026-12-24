package agent

import (
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type pipeProcess struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	stdout         io.ReadCloser
	ttyMode        bool
	rawBinaryStdin bool

	waitOnce sync.Once
	waitCode int
	waitErr  error
	doneCh   chan struct{}

	mu          sync.Mutex
	stdinClosed bool
	exited      bool
	interrupted bool
	cols, rows  int
	killTimer   *time.Timer
}

func SpawnPipe(opts SpawnOptions) (PtyProcess, error) {
	if !opts.TTY {
		// Keep TTY false explicit.
	}
	cols, rows := ClampTermSize(opts.Cols, opts.Rows)
	cmd := newShellCmd(opts.Shell, opts.Command)
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	cmd.Env = buildProcessEnv(opts.Env)
	SetChildProcessAttr(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = pw.Close()
		_ = pr.Close()
		return nil, err
	}

	p := &pipeProcess{
		cmd:            cmd,
		stdin:          stdin,
		stdout:         pr,
		ttyMode:        opts.TTY,
		rawBinaryStdin: opts.RawBinaryStdin,
		doneCh:         make(chan struct{}),
		cols:           cols,
		rows:           rows,
	}

	go func() {
		err := cmd.Wait()
		_ = pw.Close()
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

	return p, nil
}

func (p *pipeProcess) Read(b []byte) (int, error) {
	return p.stdout.Read(b)
}

func (p *pipeProcess) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if !p.rawBinaryStdin {
		if p.ttyMode && len(b) == 1 && b[0] == 0x03 {
			p.mu.Lock()
			alreadyInterrupted := p.interrupted
			p.interrupted = true
			p.mu.Unlock()
			if alreadyInterrupted {
				_ = p.Kill("SIGTERM")
			} else {
				_ = p.Kill("SIGINT")
			}
			return 1, nil
		}
		if len(b) == 1 && b[0] == 0x04 {
			_ = p.CloseStdin()
			return 1, nil
		}
		if p.ttyMode {
			norm := make([]byte, len(b))
			for i, c := range b {
				if c == 0x0d {
					norm[i] = 0x0a
				} else {
					norm[i] = c
				}
			}
			b = norm
		}
	}

	p.mu.Lock()
	closed := p.stdinClosed
	p.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	return p.stdin.Write(b)
}

func (p *pipeProcess) Resize(cols, rows int) error {
	c, r := ClampTermSize(cols, rows)
	p.mu.Lock()
	p.cols = c
	p.rows = r
	p.mu.Unlock()
	return nil
}

func (p *pipeProcess) CloseStdin() error {
	p.mu.Lock()
	if p.stdinClosed {
		p.mu.Unlock()
		return nil
	}
	p.stdinClosed = true
	p.mu.Unlock()
	return p.stdin.Close()
}

func (p *pipeProcess) Wait() (int, error) {
	<-p.doneCh
	return p.waitCode, p.waitErr
}

func (p *pipeProcess) Kill(sig string) error {
	pid := p.PID()
	if pid <= 0 {
		return nil
	}
	if sig == "" {
		sig = "SIGTERM"
	}
	err := KillProcessTree(pid, sig)
	upper := strings.ToUpper(sig)
	if upper != "SIGINT" && upper != "SIGKILL" {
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

func (p *pipeProcess) PID() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}
