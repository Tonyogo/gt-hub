// @ts-ignore
import { StreamSessionManager, hasSystemPython3, PosixPtyDriver, InteractivePipeDriver, NodePtyDriver, tryRequirePty, getDefaultShell } from '../scripts/gt.js';
import { BIN_MSG_TYPE, decodeBinaryPacket } from '../src/shared/protocol/binaryProtocol';

function collectStreamOutput(messages: any[], taskId: string): string {
  return messages
    .map((m) => {
      if (Buffer.isBuffer(m)) {
        const decoded = decodeBinaryPacket(m);
        if (decoded && decoded.msgType === BIN_MSG_TYPE.STREAM_OUTPUT && decoded.id === taskId) {
          return decoded.payload.toString('utf-8');
        }
        return '';
      }
      if (m && m.type === 'cmd_stream_data' && m.taskId === taskId && m.data) {
        return Buffer.from(m.data, 'base64').toString('utf-8');
      }
      return '';
    })
    .join('');
}

describe('StreamSessionManager PTY Fallback & Interactive Execution', () => {
  jest.setTimeout(25000);
  it('detects and selects available pty drivers correctly', () => {
    const messages: any[] = [];
    const mgr = new StreamSessionManager((msg: any) => messages.push(msg));
    expect(typeof mgr.startStream).toBe('function');
    expect(typeof hasSystemPython3).toBe('function');
    expect(typeof hasSystemPython3()).toBe('boolean');
  });

  it('runs Layer 1 NodePtyDriver when available', (done) => {
    if (!tryRequirePty()) {
      return done();
    }
    const messages: any[] = [];
    const taskId = `test-node-pty-${Date.now()}`;
    const mgr = new StreamSessionManager((msg: any) => {
      messages.push(msg);
      if (msg.taskId === taskId && msg.type === 'cmd_stream_exit') {
        const fullOutput = collectStreamOutput(messages, taskId);

        expect(fullOutput).toContain('NODE_PTY_OK');
        expect(msg.exitCode).toBe(0);
        done();
      }
    });

    mgr.startStream({
      taskId,
      command: 'echo NODE_PTY_OK',
      tty: true,
    });

    const session = mgr.sessions.get(taskId);
    expect(session?.driverType).toBe('node-pty');
  });

  it('runs Layer 2 PosixPtyDriver with fallback and handles raw CR input', (done) => {
    const messages: any[] = [];
    const taskId = `test-posix-pty-${Date.now()}`;
    const mgr = new StreamSessionManager((msg: any) => {
      messages.push(msg);
      if (msg.taskId === taskId && msg.type === 'cmd_stream_exit') {
        const fullOutput = collectStreamOutput(messages, taskId);

        expect(fullOutput).toContain('POSIX_PTY_WORKS');
        expect(msg.exitCode).toBe(0);
        done();
      }
    });

    mgr.startStream({
      taskId,
      command: 'bash',
      tty: true,
      interactive: true,
      cols: 80,
      rows: 24,
      timeoutMs: 10000,
      _forceFallback: true,
    });

    const session = mgr.sessions.get(taskId);
    expect(['posix-pty', 'pipe-fallback']).toContain(session?.driverType);

    // Test resize
    mgr.resize(taskId, 100, 30);

    setTimeout(() => {
      mgr.writeInput(taskId, Buffer.from('echo POSIX_PTY_WORKS\r').toString('base64'));
      setTimeout(() => {
        mgr.writeInput(taskId, Buffer.from('exit\r').toString('base64'));
      }, 500);
    }, 300);
  });

  it('dynamically resizes PosixPtyDriver terminal window size via ioctl and SIGWINCH', (done) => {
    if (!hasSystemPython3()) {
      done();
      return;
    }
    const messages: any[] = [];
    const taskId = `test-posix-pty-resize-${Date.now()}`;
    const mgr = new StreamSessionManager((msg: any) => {
      messages.push(msg);
      if (msg.taskId === taskId && msg.type === 'cmd_stream_exit') {
        const fullOutput = collectStreamOutput(messages, taskId);

        expect(msg.exitCode).toBe(0);
        // Expect stty size to reflect new dimensions (rows cols => 18 45)
        expect(fullOutput).toMatch(/18\s+45/);
        done();
      }
    });

    mgr.startStream({
      taskId,
      command: 'bash',
      tty: true,
      interactive: true,
      cols: 80,
      rows: 24,
      timeoutMs: 10000,
      _forceFallback: true,
    });

    const session = mgr.sessions.get(taskId);
    expect(session?.driverType).toBe('posix-pty');

    // Wait a brief moment for bash to spawn, then trigger resize to mobile-like dimensions (45 cols, 18 rows)
    setTimeout(() => {
      mgr.resize(taskId, 45, 18);
      setTimeout(() => {
        mgr.writeInput(taskId, Buffer.from('stty size\r').toString('base64'));
        setTimeout(() => {
          mgr.writeInput(taskId, Buffer.from('exit\r').toString('base64'));
        }, 500);
      }, 300);
    }, 200);
  }, 10000);

  it('runs Layer 3 InteractivePipeDriver with CR-to-LF translation and warning notice', (done) => {
    const messages: any[] = [];
    const taskId = `test-pipe-fallback-${Date.now()}`;
    const mgr = new StreamSessionManager((msg: any) => {
      messages.push(msg);
      if (msg.taskId === taskId && msg.type === 'cmd_stream_exit') {
        const fullOutput = collectStreamOutput(messages, taskId);

        expect(fullOutput).toContain('[Warning] node-pty not available on agent; running in interactive pipe mode.');
        expect(fullOutput).toContain('PIPE_WORKS');
        expect(msg.exitCode).toBe(0);
        done();
      }
    });

    mgr.startStream({
      taskId,
      command: 'bash',
      tty: true,
      interactive: true,
      cols: 80,
      rows: 24,
      timeoutMs: 10000,
      _forcePipeFallback: true,
    });

    const session = mgr.sessions.get(taskId);
    expect(session?.driverType).toBe('pipe-fallback');

    setTimeout(() => {
      mgr.writeInput(taskId, Buffer.from('echo PIPE_WORKS\r').toString('base64'));
      setTimeout(() => {
        mgr.writeInput(taskId, Buffer.from('exit\r').toString('base64'));
      }, 500);
    }, 300);
  });

  it('handles Ctrl+C (0x03) in InteractivePipeDriver by sending SIGINT', (done) => {
    const messages: any[] = [];
    const taskId = `test-pipe-sigint-${Date.now()}`;
    const mgr = new StreamSessionManager((msg: any) => {
      messages.push(msg);
      if (msg.taskId === taskId && msg.type === 'cmd_stream_exit') {
        // Exit triggered by SIGINT or killed
        expect(mgr.sessions.has(taskId)).toBe(false);
        done();
      }
    });

    mgr.startStream({
      taskId,
      command: 'sleep 30',
      tty: true,
      _forcePipeFallback: true,
    });

    const session = mgr.sessions.get(taskId);
    expect(session?.driverType).toBe('pipe-fallback');

    setTimeout(() => {
      // Send Ctrl+C
      mgr.writeInput(taskId, Buffer.from([0x03]).toString('base64'));
    }, 200);
  });

  it('handles Ctrl+D (0x04) in InteractivePipeDriver by closing stdin', (done) => {
    const messages: any[] = [];
    const taskId = `test-pipe-eof-${Date.now()}`;
    const mgr = new StreamSessionManager((msg: any) => {
      messages.push(msg);
      if (msg.taskId === taskId && msg.type === 'cmd_stream_exit') {
        expect(mgr.sessions.has(taskId)).toBe(false);
        done();
      }
    });

    mgr.startStream({
      taskId,
      command: 'bash',
      tty: true,
      _forcePipeFallback: true,
    });

    const session = mgr.sessions.get(taskId);
    expect(session?.driverType).toBe('pipe-fallback');

    setTimeout(() => {
      // Send Ctrl+D (EOF)
      mgr.writeInput(taskId, Buffer.from([0x04]).toString('base64'));
    }, 300);
  });

  it('cleans up session and processes on timeout', (done) => {
    const messages: any[] = [];
    const taskId = `test-timeout-${Date.now()}`;
    const mgr = new StreamSessionManager((msg: any) => {
      messages.push(msg);
      if (msg.taskId === taskId && msg.type === 'cmd_stream_exit') {
        expect(mgr.sessions.has(taskId)).toBe(false);
        done();
      }
    });

    mgr.startStream({
      taskId,
      command: 'sleep 10',
      tty: true,
      timeoutMs: 400,
      _forcePipeFallback: true,
    });

    expect(mgr.sessions.has(taskId)).toBe(true);
  });

  it('kills all running sessions with killAll', () => {
    const messages: any[] = [];
    const mgr = new StreamSessionManager((msg: any) => messages.push(msg));
    const taskId1 = `test-kill-1-${Date.now()}`;
    const taskId2 = `test-kill-2-${Date.now()}`;

    mgr.startStream({ taskId: taskId1, command: 'sleep 10', tty: true, _forcePipeFallback: true });
    mgr.startStream({ taskId: taskId2, command: 'sleep 10', tty: true, _forcePipeFallback: true });

    expect(mgr.sessions.size).toBe(2);
    mgr.killAll();
    expect(mgr.sessions.size).toBe(0);
  });

  it('tryRequirePty resolves node-pty with local fallback or respects GT_DISABLE_NODE_PTY', () => {
    const originalEnv = process.env.GT_DISABLE_NODE_PTY;
    try {
      delete process.env.GT_DISABLE_NODE_PTY;
      const loaded = tryRequirePty();
      expect(loaded).toBeDefined();

      process.env.GT_DISABLE_NODE_PTY = '1';
      expect(tryRequirePty()).toBeNull();
    } finally {
      if (originalEnv !== undefined) {
        process.env.GT_DISABLE_NODE_PTY = originalEnv;
      } else {
        delete process.env.GT_DISABLE_NODE_PTY;
      }
    }
  });

  it('getDefaultShell resolves existing system shell safely', () => {
    const shell = getDefaultShell();
    expect(typeof shell).toBe('string');
    expect(shell.length).toBeGreaterThan(0);
    // Custom option override
    expect(getDefaultShell({ shell: '/bin/customsh' })).toBe('/bin/customsh');
  });

  it('PosixPtyDriver survives BlockingIOError and short writes under raw-mode stdin backpressure without dropping bytes or closing stdin', async () => {
    if (!hasSystemPython3()) {
      return;
    }

    const crypto = await import('crypto');
    const burstChunks: Buffer[] = [];
    for (let i = 0; i < 16; i++) {
      const prefix = `C${String(i).padStart(2, '0')}:`;
      const fill = 'x'.repeat(1024 - prefix.length - 1);
      burstChunks.push(Buffer.from(`${prefix}${fill}\n`, 'utf-8'));
    }
    const expectedBurst = Buffer.concat(burstChunks);
    const expectedLen = expectedBurst.length;
    const expectedHash = crypto.createHash('sha256').update(expectedBurst).digest('hex');

    const childPy = [
      'import os, sys, termios, time, select, hashlib',
      'fd = sys.stdin.fileno()',
      'attrs = termios.tcgetattr(fd)',
      'attrs[3] &= ~(termios.ICANON | termios.ECHO | termios.ISIG)',
      'attrs[0] &= ~(termios.ICRNL | termios.IXON)',
      'termios.tcsetattr(fd, termios.TCSANOW, attrs)',
      'sys.stdout.write("READY\\n")',
      'sys.stdout.flush()',
      // Pause consumption so master input queue fills and triggers short write + BlockingIOError
      'time.sleep(0.3)',
      'buf = bytearray()',
      'deadline = time.monotonic() + 5.0',
      `while len(buf) < ${expectedLen} and time.monotonic() < deadline:`,
      '    r, _, _ = select.select([fd], [], [], 0.05)',
      '    if r:',
      '        chunk = os.read(fd, 4096)',
      '        if not chunk: break',
      '        buf.extend(chunk)',
      'h = hashlib.sha256(bytes(buf)).hexdigest()',
      'sys.stdout.write(f"BURST:{len(buf)}:{h}\\n")',
      'sys.stdout.flush()',
      `if len(buf) != ${expectedLen} or h != "${expectedHash}":`,
      '    sys.exit(2)',
      'follow = bytearray()',
      'deadline2 = time.monotonic() + 5.0',
      'while b"AFTER_BACKPRESSURE\\n" not in follow and time.monotonic() < deadline2:',
      '    r, _, _ = select.select([fd], [], [], 0.05)',
      '    if r:',
      '        chunk = os.read(fd, 1024)',
      '        if not chunk: break',
      '        follow.extend(chunk)',
      'if b"AFTER_BACKPRESSURE\\n" in follow:',
      '    sys.stdout.write("FOLLOWUP_OK\\n")',
      '    sys.stdout.flush()',
      '    sys.exit(0)',
      'sys.stdout.write("FOLLOWUP_TIMEOUT\\n")',
      'sys.stdout.flush()',
      'sys.exit(3)',
    ].join('\n');

    const encodedPy = Buffer.from(childPy, 'utf-8').toString('base64');
    const command = `python3 -c "import base64; exec(base64.b64decode('${encodedPy}'))"`;

    const result = await new Promise<{ output: string; code: number | null }>((resolve, reject) => {
      let output = '';
      let burstSent = false;
      let followupSent = false;
      const timer = setTimeout(() => {
        driver.kill('SIGKILL');
        reject(new Error(`Timed out waiting for PosixPtyDriver backpressure test. Output so far:\n${output}`));
      }, 15000);

      const driver = new PosixPtyDriver({
        command,
        shell: '/bin/sh',
        cwd: process.cwd(),
        env: { ...process.env, TERM: 'xterm-256color' } as Record<string, string>,
        cols: 80,
        rows: 24,
        onData: (chunk: Buffer | string) => {
          output += Buffer.isBuffer(chunk) ? chunk.toString('utf-8') : String(chunk);
          if (!burstSent && output.includes('READY')) {
            burstSent = true;
            for (const c of burstChunks) {
              driver.write(c);
            }
          }
          if (!followupSent && output.includes(`BURST:${expectedLen}:${expectedHash}`)) {
            followupSent = true;
            driver.write('AFTER_BACKPRESSURE\n');
          }
        },
        onExit: (code: number | null) => {
          clearTimeout(timer);
          resolve({ output, code });
        },
      });
    });

    expect(result.output).toContain(`BURST:${expectedLen}:${expectedHash}`);
    expect(result.output).toContain('FOLLOWUP_OK');
    expect(result.code).toBe(0);
  }, 20000);

  it('PosixPtyDriver closes inherited ctl_fd (FD 3) before exec in child process', async () => {
    if (!hasSystemPython3()) {
      return;
    }

    const childPy = [
      'import os, errno, sys',
      'try:',
      '    os.fstat(3)',
      '    print("FD3_LEAKED")',
      '    sys.exit(1)',
      'except OSError as e:',
      '    if e.errno == errno.EBADF:',
      '        print("FD3_CLOSED")',
      '        sys.exit(0)',
      '    print(f"FD3_ERR:{e.errno}")',
      '    sys.exit(2)',
    ].join('\n');

    const encodedPy = Buffer.from(childPy, 'utf-8').toString('base64');
    const command = `python3 -c "import base64; exec(base64.b64decode('${encodedPy}'))"`;

    const result = await new Promise<{ output: string; code: number | null }>((resolve, reject) => {
      let output = '';
      const timer = setTimeout(() => {
        driver.kill('SIGKILL');
        reject(new Error(`Timed out waiting for FD 3 check. Output:\n${output}`));
      }, 10000);

      const driver = new PosixPtyDriver({
        command,
        shell: '/bin/sh',
        cwd: process.cwd(),
        env: { ...process.env, TERM: 'xterm-256color' } as Record<string, string>,
        cols: 80,
        rows: 24,
        onData: (chunk: Buffer | string) => {
          output += Buffer.isBuffer(chunk) ? chunk.toString('utf-8') : String(chunk);
        },
        onExit: (code: number | null) => {
          clearTimeout(timer);
          resolve({ output, code });
        },
      });
    });

    expect(result.output).toContain('FD3_CLOSED');
    expect(result.output).not.toContain('FD3_LEAKED');
    expect(result.code).toBe(0);
  }, 15000);

  it('PosixPtyDriver drains large stdout burst without truncation on immediate child exit', async () => {
    if (!hasSystemPython3()) {
      return;
    }

    const lineCount = 1024;
    const childPy = [
      'import sys',
      `for i in range(${lineCount}):`,
      '    sys.stdout.write(f"L{i:04d}:" + ("Z" * 58) + "\\n")',
      'sys.stdout.write("END_DRAIN_MARKER\\n")',
      'sys.stdout.flush()',
      'sys.exit(0)',
    ].join('\n');

    const encodedPy = Buffer.from(childPy, 'utf-8').toString('base64');
    const command = `python3 -c "import base64; exec(base64.b64decode('${encodedPy}'))"`;

    const result = await new Promise<{ output: string; code: number | null }>((resolve, reject) => {
      let output = '';
      const timer = setTimeout(() => {
        driver.kill('SIGKILL');
        reject(new Error(`Timed out waiting for stdout drain test. Output length=${output.length}`));
      }, 10000);

      const driver = new PosixPtyDriver({
        command,
        shell: '/bin/sh',
        cwd: process.cwd(),
        env: { ...process.env, TERM: 'xterm-256color' } as Record<string, string>,
        cols: 80,
        rows: 24,
        onData: (chunk: Buffer | string) => {
          output += Buffer.isBuffer(chunk) ? chunk.toString('utf-8') : String(chunk);
        },
        onExit: (code: number | null) => {
          clearTimeout(timer);
          resolve({ output, code });
        },
      });
    });

    const normalized = result.output.replace(/\r\n/g, '\n');
    expect(result.code).toBe(0);
    expect(normalized).toContain('L0000:' + 'Z'.repeat(58));
    expect(normalized).toContain(`L${String(lineCount - 1).padStart(4, '0')}:` + 'Z'.repeat(58));
    expect(normalized).toContain('END_DRAIN_MARKER');
    const matchedLines = normalized.match(/^L\d{4}:Z{58}$/gm) || [];
    expect(matchedLines.length).toBe(lineCount);
  }, 15000);

  it('PosixPtyDriver handles stdout backpressure and short writes during child exit drain without data loss', async () => {
    if (!hasSystemPython3()) {
      return;
    }

    const lineCount = 2048;
    const childPy = [
      'import os, sys',
      'lines = [f"B{i:04d}:" + ("Q" * 58) + "\\n" for i in range(' + lineCount + ')]',
      'lines.append("END_BACKPRESSURE_DRAIN\\n")',
      'payload = "".join(lines).encode("utf-8")',
      'view = memoryview(payload)',
      'off = 0',
      'while off < len(view):',
      '    off += os.write(1, view[off:])',
      'sys.exit(0)',
    ].join('\n');

    const encodedPy = Buffer.from(childPy, 'utf-8').toString('base64');
    const command = `python3 -c "import base64; exec(base64.b64decode('${encodedPy}'))"`;

    const startedAt = Date.now();
    const result = await new Promise<{ output: string; code: number | null; elapsedMs: number }>((resolve, reject) => {
      let output = '';
      let resumeTimer: NodeJS.Timeout | null = null;
      const timer = setTimeout(() => {
        if (resumeTimer) clearTimeout(resumeTimer);
        driver.kill('SIGKILL');
        reject(new Error(`Timed out waiting for stdout backpressure test. Output length=${output.length}`));
      }, 10000);

      const driver = new PosixPtyDriver({
        command,
        shell: '/bin/sh',
        cwd: process.cwd(),
        env: { ...process.env, TERM: 'xterm-256color' } as Record<string, string>,
        cols: 80,
        rows: 24,
        onData: (chunk: Buffer | string) => {
          output += Buffer.isBuffer(chunk) ? chunk.toString('utf-8') : String(chunk);
        },
        onExit: (code: number | null) => {
          clearTimeout(timer);
          if (resumeTimer) clearTimeout(resumeTimer);
          resolve({ output, code, elapsedMs: Date.now() - startedAt });
        },
      });

      // Pause Node stdout consumption briefly to force kernel socket backpressure & short writes on Python stdout_fileno
      driver.proc.stdout?.pause();
      resumeTimer = setTimeout(() => {
        driver.proc.stdout?.resume();
      }, 250);
    });

    const normalized = result.output.replace(/\r\n/g, '\n');
    expect(result.elapsedMs).toBeGreaterThanOrEqual(230);
    expect(result.code).toBe(0);
    expect(normalized).toContain('END_BACKPRESSURE_DRAIN');
    const matchedLines = normalized.match(/^B\d{4}:Q{58}$/gm) || [];
    expect(matchedLines.length).toBe(lineCount);
  }, 15000);
});
