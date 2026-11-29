import os from 'os';
import path from 'path';
import fs from 'fs';
import { spawn, execSync, ChildProcess } from 'child_process';
import { killProcessTree } from '../tasks/taskManager';

let _spawnHelperChecked = false;
export function ensureSpawnHelperPermissions(): void {
  if (_spawnHelperChecked || os.platform() === 'win32') return;
  _spawnHelperChecked = true;
  try {
    const candidateDirs = [
      path.resolve(__dirname, '../../../node_modules/node-pty/prebuilds'),
      path.resolve(__dirname, '../../../../node_modules/node-pty/prebuilds'),
      path.resolve(__dirname, '../../node_modules/node-pty/prebuilds'),
      path.resolve(process.cwd(), 'node_modules/node-pty/prebuilds'),
    ];

    for (const prebuildsDir of candidateDirs) {
      if (fs.existsSync(prebuildsDir)) {
        const archDirs = fs.readdirSync(prebuildsDir);
        for (const arch of archDirs) {
          const helper = path.join(prebuildsDir, arch, 'spawn-helper');
          if (fs.existsSync(helper)) {
            const stat = fs.statSync(helper);
            if ((stat.mode & 0o111) === 0) {
              fs.chmodSync(helper, 0o755);
            }
          }
        }
      }
    }
  } catch {
    // Silently continue
  }
}

let _cachedPtyModule: any = undefined;
export function tryRequirePty(): any {
  if (process.env.GT_DISABLE_NODE_PTY) return null;
  ensureSpawnHelperPermissions();
  if (_cachedPtyModule !== undefined) return _cachedPtyModule;
  try {
    _cachedPtyModule = require('node-pty');
    return _cachedPtyModule;
  } catch {}
  try {
    const cwdReq = require('module').createRequire(path.join(process.cwd(), 'dummy.js'));
    _cachedPtyModule = cwdReq('node-pty');
    return _cachedPtyModule;
  } catch {}
  try {
    const candidatePaths = [
      process.env.NODE_PATH,
      '/usr/lib/node_modules',
      '/usr/local/lib/node_modules',
      process.env.HOME ? path.join(process.env.HOME, '.node_modules') : null,
      process.env.HOME ? path.join(process.env.HOME, 'node_modules') : null,
    ].filter(Boolean) as string[];
    for (const p of candidatePaths) {
      try {
        const req = require('module').createRequire(path.join(p, 'dummy.js'));
        const mod = req('node-pty');
        if (mod) {
          _cachedPtyModule = mod;
          return _cachedPtyModule;
        }
      } catch {}
    }
  } catch {}
  _cachedPtyModule = null;
  return null;
}

let _cachedHasPython3: boolean | undefined = undefined;
export function hasSystemPython3(forceRefresh: boolean = false): boolean {
  if (!forceRefresh && _cachedHasPython3 !== undefined) return _cachedHasPython3;
  if (os.platform() === 'win32') {
    _cachedHasPython3 = false;
    return false;
  }
  try {
    const res = execSync('python3 -c "import pty; print(1)"', { stdio: 'pipe', timeout: 1000 });
    _cachedHasPython3 = res.toString().trim() === '1';
  } catch {
    _cachedHasPython3 = false;
  }
  return _cachedHasPython3;
}

export interface PtyDriverOptions {
  command: string;
  shell: string;
  cwd: string;
  env: Record<string, string>;
  cols?: number;
  rows?: number;
  tty?: boolean;
  rawBinaryStdin?: boolean;
  onData: (data: Buffer | string) => void;
  onExit: (code: number | null, signal: string | null) => void;
}

export class NodePtyDriver {
  public onData: (data: any) => void;
  public onExit: (code: number | null, signal: string | null) => void;
  public proc: any;
  private exited = false;
  private killEscalationTimer: NodeJS.Timeout | null = null;

  constructor({ command, shell, cwd, env, cols, rows, onData, onExit }: PtyDriverOptions) {
    this.onData = onData;
    this.onExit = onExit;
    const isWindows = os.platform() === 'win32';
    const shellArgs = isWindows
      ? (shell.toLowerCase().includes('powershell') ? ['-Command', command] : ['/c', command])
      : ['-c', command];

    const pty = tryRequirePty();
    if (!pty) {
      throw new Error('node-pty module is not available');
    }

    this.proc = pty.spawn(shell, shellArgs, {
      name: 'xterm-256color',
      cols: cols || 80,
      rows: rows || 24,
      cwd,
      env,
    });

    this.proc.onData((data: any) => this.onData(data));
    this.proc.onExit(({ exitCode, signal }: { exitCode: number; signal: string }) => {
      this.exited = true;
      if (this.killEscalationTimer) {
        clearTimeout(this.killEscalationTimer);
        this.killEscalationTimer = null;
      }
      this.onExit(exitCode, signal);
    });
  }

  write(buf: Buffer | string): void {
    if (this.proc) {
      try {
        const str = Buffer.isBuffer(buf) ? buf.toString('utf-8') : String(buf);
        this.proc.write(str);
      } catch {}
    }
  }

  resize(cols: number, rows: number): void {
    if (this.proc && typeof this.proc.resize === 'function') {
      try {
        this.proc.resize(Math.max(10, cols || 80), Math.max(5, rows || 24));
      } catch {}
    }
  }

  kill(signal: string = 'SIGTERM'): void {
    if (!this.proc) return;
    if (signal === 'SIGINT') {
      try {
        this.proc.kill('SIGINT');
      } catch {}
      return;
    }

    const isWindows = os.platform() === 'win32';
    const pid = this.proc.pid;

    if (isWindows) {
      try { this.proc.kill(); } catch {}
      if (pid) {
        killProcessTree(pid, 'SIGKILL');
      }
      return;
    }

    try {
      this.proc.kill('SIGHUP');
    } catch {
      try {
        this.proc.kill('SIGTERM');
      } catch {}
    }

    try {
      (this.proc as any).destroy?.();
    } catch {}

    if (this.killEscalationTimer) {
      clearTimeout(this.killEscalationTimer);
      this.killEscalationTimer = null;
    }

    this.killEscalationTimer = setTimeout(() => {
      this.killEscalationTimer = null;
      if (!this.exited && pid) {
        try {
          process.kill(pid, 0);
          try { process.kill(-pid, 'SIGKILL'); } catch {}
          try { process.kill(pid, 'SIGKILL'); } catch {}
        } catch {}
      }
    }, 1000);
    this.killEscalationTimer.unref();
  }
}

export class PosixPtyDriver {
  public onData: (data: any) => void;
  public onExit: (code: number | null, signal: string | null) => void;
  public cols: number;
  public rows: number;
  public proc: ChildProcess;
  public ctlStream: any;
  private exited = false;
  private stdinBackpressureLogged = false;
  private killEscalationTimer: NodeJS.Timeout | null = null;

  constructor({ command, shell, cwd, env, cols, rows, onData, onExit }: PtyDriverOptions) {
    this.onData = onData;
    this.onExit = onExit;
    this.cols = Math.max(10, Math.min(500, Math.floor(cols || 80)));
    this.rows = Math.max(5, Math.min(200, Math.floor(rows || 24)));

    const pyScript = `
import os, sys, pty, termios, fcntl, struct, select, signal, atexit, errno, time

cols, rows = int(sys.argv[1]), int(sys.argv[2])
cmd_to_run = sys.argv[3:]

master, slave = pty.openpty()
try:
    attrs = termios.tcgetattr(slave)
    attrs[0] &= ~termios.IXON
    termios.tcsetattr(slave, termios.TCSANOW, attrs)
except Exception:
    pass
try:
    fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))
except Exception:
    pass

pid = os.fork()
if pid == 0:
    os.close(master)
    os.setsid()
    try:
        fcntl.ioctl(slave, termios.TIOCSCTTY, 0)
    except Exception:
        pass
    os.dup2(slave, 0)
    os.dup2(slave, 1)
    os.dup2(slave, 2)
    if slave > 2:
        os.close(slave)
    try:
        os.closerange(3, 256)
    except Exception:
        try:
            os.close(3)
        except Exception:
            pass
    os.execvp(cmd_to_run[0], cmd_to_run)
else:
    os.close(slave)
    def sig_resize(signum, frame):
        pass
    signal.signal(signal.SIGWINCH, sig_resize)

    def cleanup():
        try:
            os.killpg(pid, signal.SIGKILL)
        except Exception:
            try:
                os.kill(pid, signal.SIGKILL)
            except Exception:
                pass
    atexit.register(cleanup)

    def sig_cleanup(signum, frame):
        cleanup()
        sys.exit(128 + signum)
    signal.signal(signal.SIGTERM, sig_cleanup)
    signal.signal(signal.SIGINT, sig_cleanup)
    try:
        signal.signal(signal.SIGHUP, signal.SIG_IGN)
    except Exception:
        pass

    def set_nonblocking(fd):
        fl = fcntl.fcntl(fd, fcntl.F_GETFL)
        fcntl.fcntl(fd, fcntl.F_SETFL, fl | os.O_NONBLOCK)

    def is_would_block(exc):
        return isinstance(exc, BlockingIOError) or getattr(exc, "errno", None) in (errno.EAGAIN, errno.EWOULDBLOCK)

    def safe_close(fd):
        try:
            os.close(fd)
        except OSError:
            pass

    def log_diag(msg):
        try:
            os.write(2, ("[PosixPty] " + msg + "\\n").encode("utf-8", "replace"))
        except OSError:
            pass

    def status_to_exitcode(status):
        if hasattr(os, "waitstatus_to_exitcode"):
            return os.waitstatus_to_exitcode(status)
        return os.WEXITSTATUS(status) if os.WIFEXITED(status) else (128 + os.WTERMSIG(status))

    # Non-blocking buffered IO loop between sys.stdin/stdout, ctl_fd, and master
    set_nonblocking(master)
    stdin_fileno = sys.stdin.fileno()
    stdout_fileno = sys.stdout.fileno()
    try:
        set_nonblocking(stdin_fileno)
    except OSError as exc:
        log_diag(f"failed to set stdin non-blocking: {exc}")
    try:
        set_nonblocking(stdout_fileno)
    except OSError as exc:
        log_diag(f"failed to set stdout non-blocking: {exc}")

    stdin_closed = False
    stdout_closed = False
    master_closed = False

    ctl_fd = 3
    ctl_closed = False
    try:
        set_nonblocking(ctl_fd)
    except OSError:
        ctl_closed = True

    ctl_buf = ""
    pending_to_master = bytearray()
    pending_to_stdout = bytearray()
    child_exited = False
    child_status = 0
    drain_deadline = 0.0

    while True:
        read_fds = []
        write_fds = []
        if not master_closed and not stdout_closed and len(pending_to_stdout) == 0:
            read_fds.append(master)
        if not child_exited:
            if not stdin_closed and not master_closed and len(pending_to_master) == 0:
                read_fds.append(stdin_fileno)
            if not ctl_closed:
                read_fds.append(ctl_fd)
            if not master_closed and len(pending_to_master) > 0:
                write_fds.append(master)
        if not stdout_closed and len(pending_to_stdout) > 0:
            write_fds.append(stdout_fileno)

        select_timeout = 0.05 if not child_exited else (0.05 if len(pending_to_stdout) > 0 else 0.0)
        try:
            r, w, _ = select.select(read_fds, write_fds, [], select_timeout)
        except InterruptedError:
            continue
        except (OSError, ValueError) as exc:
            log_diag(f"select error: {exc}")
            break

        if not child_exited and not ctl_closed and ctl_fd in r:
            try:
                ctl_data = os.read(ctl_fd, 1024)
                if not ctl_data:
                    ctl_closed = True
                    safe_close(ctl_fd)
                else:
                    ctl_buf += ctl_data.decode("utf-8", "replace")
                    while "\\n" in ctl_buf:
                        line, ctl_buf = ctl_buf.split("\\n", 1)
                        line = line.strip()
                        if line.startswith("RESIZE "):
                            parts = line.split()
                            if len(parts) >= 3:
                                try:
                                    new_cols, new_rows = int(parts[1]), int(parts[2])
                                    fcntl.ioctl(master, termios.TIOCSWINSZ, struct.pack("HHHH", new_rows, new_cols, 0, 0))
                                except Exception as exc:
                                    log_diag(f"resize ioctl failed: {exc}")
            except InterruptedError:
                pass
            except OSError as exc:
                if not is_would_block(exc):
                    log_diag(f"ctl_fd read error (errno={exc.errno}): {exc}")
                    ctl_closed = True
                    safe_close(ctl_fd)

        just_read_stdin = False
        if not child_exited and not stdin_closed and not master_closed and len(pending_to_master) == 0 and stdin_fileno in r:
            try:
                data = os.read(stdin_fileno, 16384)
                if not data:
                    stdin_closed = True
                    safe_close(stdin_fileno)
                else:
                    pending_to_master.extend(data)
                    just_read_stdin = True
            except InterruptedError:
                pass
            except OSError as exc:
                if not is_would_block(exc):
                    log_diag(f"stdin read error (errno={exc.errno}): {exc}")
                    stdin_closed = True
                    safe_close(stdin_fileno)

        if not child_exited and not master_closed and len(pending_to_master) > 0 and (just_read_stdin or master in w):
            try:
                written = os.write(master, pending_to_master)
                if written > 0:
                    del pending_to_master[:written]
            except InterruptedError:
                pass
            except OSError as exc:
                if not is_would_block(exc):
                    log_diag(f"master write error (errno={exc.errno}): {exc}")
                    pending_to_master.clear()
                    master_closed = True

        just_read_master = False
        if not master_closed and not stdout_closed and len(pending_to_stdout) == 0 and (master in r or child_exited):
            try:
                data = os.read(master, 16384)
                if not data:
                    master_closed = True
                else:
                    pending_to_stdout.extend(data)
                    just_read_master = True
            except InterruptedError:
                pass
            except OSError as exc:
                if is_would_block(exc):
                    if child_exited:
                        master_closed = True
                elif exc.errno == errno.EIO:
                    master_closed = True
                else:
                    log_diag(f"master read error (errno={exc.errno}): {exc}")
                    master_closed = True

        if not stdout_closed and len(pending_to_stdout) > 0 and (just_read_master or stdout_fileno in w):
            try:
                written = os.write(stdout_fileno, pending_to_stdout)
                if written > 0:
                    del pending_to_stdout[:written]
            except InterruptedError:
                pass
            except OSError as exc:
                if not is_would_block(exc):
                    log_diag(f"stdout write error (errno={exc.errno}): {exc}")
                    pending_to_stdout.clear()
                    stdout_closed = True
                    safe_close(stdout_fileno)

        if not child_exited:
            try:
                wpid, status = os.waitpid(pid, os.WNOHANG)
                if wpid != 0:
                    child_exited = True
                    child_status = status
                    drain_deadline = time.monotonic() + 2.0
            except ChildProcessError:
                child_exited = True
                child_status = 0
                drain_deadline = time.monotonic() + 2.0

        if child_exited:
            if (master_closed or stdout_closed) and (len(pending_to_stdout) == 0 or stdout_closed):
                break
            if time.monotonic() >= drain_deadline:
                log_diag(f"exit drain timed out with {len(pending_to_stdout)} pending stdout bytes")
                break
        elif master_closed and (len(pending_to_stdout) == 0 or stdout_closed):
            break

    if not child_exited:
        try:
            _, child_status = os.waitpid(pid, 0)
            exit_code = status_to_exitcode(child_status)
        except Exception:
            exit_code = 0
    else:
        exit_code = status_to_exitcode(child_status)
    sys.exit(exit_code)
`;

    const trimmed = (command || '').trim();
    const isSimpleShell = ['bash', 'sh', 'zsh'].includes(trimmed) ||
      ['/bin/bash', '/bin/sh', '/bin/zsh', '/usr/bin/bash', '/usr/bin/sh', '/usr/bin/zsh'].includes(trimmed);
    const targetArgs = isSimpleShell ? [trimmed, '-i'] : [shell, '-c', command];

    this.proc = spawn('python3', [
      '-c', pyScript,
      String(this.cols),
      String(this.rows),
      ...targetArgs
    ], {
      cwd,
      env,
      stdio: ['pipe', 'pipe', 'pipe', 'pipe'],
      detached: true,
    });

    this.ctlStream = this.proc.stdio && this.proc.stdio[3] ? this.proc.stdio[3] : null;

    this.proc.on('error', (err) => {
      console.warn(`[PosixPty] Process error: ${err.message}`);
    });
    if (this.proc.stdin) {
      this.proc.stdin.on('error', (err) => {
        console.warn(`[PosixPty] stdin error: ${err.message}`);
      });
    }
    if (this.ctlStream) {
      this.ctlStream.on('error', (err: any) => {
        console.warn(`[PosixPty] ctl stream error: ${err?.message || err}`);
      });
    }

    if (this.proc.stdout) this.proc.stdout.on('data', (chunk) => this.onData(chunk));
    if (this.proc.stderr) {
      this.proc.stderr.on('data', (chunk) => {
        const msg = Buffer.isBuffer(chunk) ? chunk.toString('utf-8').trim() : String(chunk).trim();
        if (msg) {
          console.warn(`[PosixPty] stderr: ${msg}`);
        }
      });
    }
    this.proc.on('close', (code, signal) => {
      this.exited = true;
      if (this.killEscalationTimer) {
        clearTimeout(this.killEscalationTimer);
        this.killEscalationTimer = null;
      }
      this.onExit(code, signal);
    });
  }

  write(buf: Buffer | string): void {
    if (this.proc && this.proc.stdin && !this.proc.stdin.destroyed && !this.proc.stdin.writableEnded) {
      try {
        const buffer = Buffer.isBuffer(buf) ? buf : Buffer.from(buf);
        const ok = this.proc.stdin.write(buffer);
        if (!ok && !this.stdinBackpressureLogged) {
          this.stdinBackpressureLogged = true;
          console.warn(`[PosixPty] stdin backpressure detected (queued=${this.proc.stdin.writableLength}B)`);
          this.proc.stdin.once('drain', () => {
            this.stdinBackpressureLogged = false;
          });
        }
      } catch (err: any) {
        console.warn(`[PosixPty] stdin write failed: ${err?.message || err}`);
      }
    }
  }

  resize(cols: number, rows: number): void {
    const targetCols = Math.max(10, Math.min(500, Math.floor(cols || 80)));
    const targetRows = Math.max(5, Math.min(200, Math.floor(rows || 24)));
    if (this.cols === targetCols && this.rows === targetRows) {
      return;
    }
    this.cols = targetCols;
    this.rows = targetRows;
    if (this.ctlStream && !this.ctlStream.destroyed && !this.ctlStream.writableEnded) {
      try {
        this.ctlStream.write(`RESIZE ${this.cols} ${this.rows}\n`);
      } catch (err: any) {
        console.warn(`[PosixPty] ctl resize write failed: ${err?.message || err}`);
      }
    }
  }

  kill(signal: string = 'SIGTERM'): void {
    if (this.ctlStream) {
      try {
        this.ctlStream.end();
      } catch {}
    }
    if (this.proc) {
      killProcessTree(this.proc, signal);
      if (signal !== 'SIGINT' && signal !== 'SIGKILL') {
        if (this.killEscalationTimer) {
          clearTimeout(this.killEscalationTimer);
          this.killEscalationTimer = null;
        }
        this.killEscalationTimer = setTimeout(() => {
          this.killEscalationTimer = null;
          if (!this.exited && this.proc) {
            killProcessTree(this.proc, 'SIGKILL');
          }
        }, 1000);
        this.killEscalationTimer.unref();
      }
    }
  }
}

export class InteractivePipeDriver {
  public onData: (data: any) => void;
  public onExit: (code: number | null, signal: string | null) => void;
  public cols: number;
  public rows: number;
  public proc: ChildProcess;
  private readonly isTtyMode: boolean;
  private readonly rawBinaryStdin: boolean;
  private exited = false;
  private killEscalationTimer: NodeJS.Timeout | null = null;

  constructor({ command, shell, cwd, env, cols, rows, tty = true, rawBinaryStdin = false, onData, onExit }: PtyDriverOptions) {
    this.onData = onData;
    this.onExit = onExit;
    this.isTtyMode = tty !== false;
    this.rawBinaryStdin = Boolean(rawBinaryStdin);
    this.cols = Math.max(10, Math.min(500, Math.floor(cols || 80)));
    this.rows = Math.max(5, Math.min(200, Math.floor(rows || 24)));

    const isWindows = os.platform() === 'win32';
    const trimmed = (command || '').trim();
    const isSimpleShell = ['bash', 'sh', 'zsh'].includes(trimmed) ||
      ['/bin/bash', '/bin/sh', '/bin/zsh', '/usr/bin/bash', '/usr/bin/sh', '/usr/bin/zsh'].includes(trimmed);

    let spawnCmd = shell;
    let spawnArgs: string[] = [];

    if (isWindows) {
      spawnArgs = shell.toLowerCase().includes('powershell') ? ['-Command', command] : ['/c', command];
    } else {
      if (isSimpleShell) {
        spawnCmd = trimmed;
        spawnArgs = ['-i'];
      } else {
        spawnArgs = ['-c', command];
      }
    }

    this.proc = spawn(spawnCmd, spawnArgs, {
      cwd,
      env,
      stdio: ['pipe', 'pipe', 'pipe'],
      detached: !isWindows,
    });

    this.proc.on('error', () => {});
    if (this.proc.stdin) this.proc.stdin.on('error', () => {});

    if (this.proc.stdout) this.proc.stdout.on('data', (chunk) => this.onData(chunk));
    if (this.proc.stderr) this.proc.stderr.on('data', (chunk) => this.onData(chunk));
    this.proc.on('close', (code, signal) => {
      this.exited = true;
      if (this.killEscalationTimer) {
        clearTimeout(this.killEscalationTimer);
        this.killEscalationTimer = null;
      }
      this.onExit(code, signal);
    });
  }

  write(buf: Buffer | string): void {
    if (!this.proc || !this.proc.stdin || this.proc.stdin.destroyed || this.proc.stdin.writableEnded) return;
    try {
      const buffer = Buffer.isBuffer(buf) ? buf : Buffer.from(buf);
      if (this.rawBinaryStdin) {
        this.proc.stdin.write(buffer);
        return;
      }
      if (this.isTtyMode && buffer.length === 1 && buffer[0] === 0x03) {
        this.kill('SIGINT');
        return;
      }
      if (buffer.length === 1 && buffer[0] === 0x04) {
        this.proc.stdin.end();
        return;
      }
      if (!this.isTtyMode) {
        this.proc.stdin.write(buffer);
        return;
      }

      const normalized = Buffer.allocUnsafe(buffer.length);
      for (let i = 0; i < buffer.length; i++) {
        normalized[i] = buffer[i] === 0x0d ? 0x0a : buffer[i];
      }
      this.proc.stdin.write(normalized);
    } catch {}
  }

  endInput(): void {
    if (this.proc && this.proc.stdin && !this.proc.stdin.destroyed && !this.proc.stdin.writableEnded) {
      try {
        this.proc.stdin.end();
      } catch {}
    }
  }

  resize(cols: number, rows: number): void {
    this.cols = Math.max(10, Math.min(500, Math.floor(cols || 80)));
    this.rows = Math.max(5, Math.min(200, Math.floor(rows || 24)));
  }

  kill(signal: string = 'SIGTERM'): void {
    if (this.proc) {
      killProcessTree(this.proc, signal);
      if (signal !== 'SIGINT' && signal !== 'SIGKILL') {
        if (this.killEscalationTimer) {
          clearTimeout(this.killEscalationTimer);
          this.killEscalationTimer = null;
        }
        this.killEscalationTimer = setTimeout(() => {
          this.killEscalationTimer = null;
          if (!this.exited && this.proc) {
            killProcessTree(this.proc, 'SIGKILL');
          }
        }, 1000);
        this.killEscalationTimer.unref();
      }
    }
  }
}
