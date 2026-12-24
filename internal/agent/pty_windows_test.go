//go:build windows

package agent

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestWindowsConPTYQuotesAndInteractive(t *testing.T) {
	p, drv, err := SpawnPTY(SpawnOptions{
		Command: `echo "hello world"`,
		Shell:   "cmd.exe",
		TTY:     true,
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("SpawnPTY echo: %v", err)
	}
	if drv != "conpty" {
		t.Skipf("got driver %s, skipping conpty-specific assertions", drv)
	}
	out := readAllWithTimeout(t, p, 5*time.Second)
	_, _ = p.Wait()
	if !strings.Contains(string(out), "hello world") {
		t.Fatalf("expected hello world in output, got %q", string(out))
	}

	ip, idrv, err := SpawnPTY(SpawnOptions{
		Command: "",
		Shell:   "cmd.exe",
		TTY:     true,
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("SpawnPTY interactive: %v", err)
	}
	if idrv != "conpty" {
		_ = ip.Kill("SIGKILL")
		t.Skipf("got driver %s", idrv)
	}
	time.Sleep(250 * time.Millisecond)
	if !IsPIDAlive(ip.PID()) {
		t.Fatalf("expected interactive cmd.exe PID %d to remain alive", ip.PID())
	}
	_ = ip.Kill("SIGKILL")
	_, _ = ip.Wait()
}

func TestWindowsKillProcessTreeSeparatesSIGINT(t *testing.T) {
	tk := buildTaskkillCmd(12345)
	if tk.SysProcAttr == nil || !tk.SysProcAttr.HideWindow {
		t.Fatalf("expected taskkill SysProcAttr.HideWindow=true, got %+v", tk.SysProcAttr)
	}

	origCtrl := generateConsoleCtrlEventFn
	origKill := runTaskkillFn
	defer func() {
		generateConsoleCtrlEventFn = origCtrl
		runTaskkillFn = origKill
	}()

	var ctrlCalls int
	var ctrlEvent, ctrlGroup uint32
	var taskkillCalls []int
	generateConsoleCtrlEventFn = func(event, groupID uint32) error {
		ctrlCalls++
		ctrlEvent = event
		ctrlGroup = groupID
		return nil
	}
	runTaskkillFn = func(pid int) error {
		taskkillCalls = append(taskkillCalls, pid)
		return nil
	}

	if err := KillProcessTree(4321, "SIGINT"); err != nil {
		t.Fatalf("KillProcessTree SIGINT: %v", err)
	}
	if ctrlCalls != 1 || ctrlEvent != ctrlBreakEvent || ctrlGroup != 4321 || len(taskkillCalls) != 0 {
		t.Fatalf("SIGINT calls: ctrl=%d (event=%d group=%d) taskkill=%v", ctrlCalls, ctrlEvent, ctrlGroup, taskkillCalls)
	}

	if err := KillProcessTree(4321, "SIGKILL"); err != nil {
		t.Fatalf("KillProcessTree SIGKILL: %v", err)
	}
	if err := KillProcessTree(4321, "SIGTERM"); err != nil {
		t.Fatalf("KillProcessTree SIGTERM: %v", err)
	}
	if len(taskkillCalls) != 2 || taskkillCalls[0] != 4321 || taskkillCalls[1] != 4321 {
		t.Fatalf("expected 2 taskkill calls for SIGKILL/SIGTERM, got %v", taskkillCalls)
	}
}

func TestWindowsIsPIDAliveExitCode259(t *testing.T) {
	cmd := exec.Command("cmd.exe", "/c", "exit", "259")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start exit 259: %v", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Wait()
	if IsPIDAlive(pid) {
		t.Fatalf("expected exited process (pid=%d, exit=259) to report IsPIDAlive=false", pid)
	}

	liveCmd := exec.Command("powershell.exe", "-NoProfile", "-Command", "Start-Sleep -Seconds 5")
	if err := liveCmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	defer func() {
		_ = liveCmd.Process.Kill()
		_ = liveCmd.Wait()
	}()
	if !IsPIDAlive(liveCmd.Process.Pid) {
		t.Fatalf("expected live process (pid=%d) to report IsPIDAlive=true", liveCmd.Process.Pid)
	}
}
