package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCronSchedulerSyncTriggerHubAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	storageFile := filepath.Join(dir, "cron.json")
	historyFile := filepath.Join(dir, "schedule", "history.json")
	cacheDir := filepath.Join(dir, "scripts", "cache")

	tm := NewTaskManager("", false)
	defer tm.Shutdown()

	var mu sync.Mutex
	var reports []CronExecutionRecord

	scriptName := "hello.sh"
	scriptContent := "#!/bin/sh\necho \"hub:$1\"\n"
	if runtime.GOOS == "windows" {
		scriptName = "hello.cmd"
		scriptContent = "@echo off\r\necho hub:%~1\r\n"
	}
	slowCmd, slowEnv := testSleepCmd(true)

	sched := NewCronScheduler(CronSchedulerOptions{
		StorageFile: storageFile,
		HistoryFile: historyFile,
		CacheDir:    cacheDir,
		TaskManager: tm,
		GetScriptContent: func(name string) (string, error) {
			if name == scriptName {
				return scriptContent, nil
			}
			return "", fmt.Errorf("missing %s", name)
		},
	})
	sched.OnReport(func(rec CronExecutionRecord) {
		mu.Lock()
		reports = append(reports, rec)
		mu.Unlock()
	})

	printCmd, printEnv := testPrintCmd("cron-cmd-ok")
	sched.SyncJobs([]CronJobConfig{
		{
			ID:          "j-cmd",
			Name:        "cmd-job",
			Cron:        "0 * * * *",
			Source:      "command",
			Command:     printCmd,
			Env:         printEnv,
			Concurrency: "forbid",
			Status:      "active",
		},
		{
			ID:          "j-paused",
			Name:        "paused-job",
			Cron:        "0 * * * *",
			Source:      "command",
			Command:     "echo paused",
			Concurrency: "forbid",
			Status:      "paused",
		},
		{
			ID:     "j-bad-cron",
			Name:   "bad",
			Cron:   "not-a-cron",
			Source: "command",
			Status: "active",
		},
		{
			ID:          "j-hub",
			Name:        "hub-job",
			Cron:        "*/5 * * * *",
			Source:      "hub",
			ScriptName:  scriptName,
			ScriptArgs:  []string{"arg with space"},
			Concurrency: "forbid",
			Status:      "active",
		},
		{
			ID:          "j-evil",
			Name:        "evil-hub",
			Cron:        "*/5 * * * *",
			Source:      "hub",
			ScriptName:  "../evil.sh",
			Concurrency: "forbid",
			Status:      "active",
		},
		{
			ID:          "j-slow",
			Name:        "slow-job",
			Cron:        "0 * * * *",
			Source:      "command",
			Command:     slowCmd,
			Env:         slowEnv,
			Concurrency: "forbid",
			Status:      "active",
		},
	}, "")

	if sched.ServerTimezone != "Asia/Shanghai" {
		t.Fatalf("default ServerTimezone = %q, want Asia/Shanghai", sched.ServerTimezone)
	}
	if got := len(sched.GetJobs()); got != 5 {
		t.Fatalf("expected 5 valid jobs (skipping invalid cron), got %d", got)
	}

	// Check cron.json permissions on Unix
	st, err := os.Stat(storageFile)
	if err != nil {
		t.Fatalf("cron.json stat: %v", err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("cron.json perm = %o, want 0600", st.Mode().Perm())
	}

	// Summaries: active has non-nil NextRunTime, paused has nil NextRunTime
	summaries := sched.GetSummaries()
	summaryByID := map[string]CronJobSummary{}
	for _, s := range summaries {
		summaryByID[s.ID] = s
	}
	if summaryByID["j-cmd"].NextRunTime == nil {
		t.Fatal("expected active job j-cmd to have NextRunTime")
	}
	if summaryByID["j-paused"].NextRunTime != nil {
		t.Fatalf("expected paused job j-paused to have nil NextRunTime, got %v", *summaryByID["j-paused"].NextRunTime)
	}

	// Trigger command job
	recCmd := sched.TriggerJob("j-cmd")
	if recCmd.Status != "completed" || recCmd.ExitCode == nil || *recCmd.ExitCode != 0 {
		t.Fatalf("j-cmd trigger failed: %+v", recCmd)
	}

	// Trigger hub script job
	recHub := sched.TriggerJob("j-hub")
	if recHub.Status != "completed" {
		t.Fatalf("j-hub trigger failed: %+v", recHub)
	}
	cachedPath := filepath.Join(cacheDir, scriptName)
	cst, err := os.Stat(cachedPath)
	if err != nil {
		t.Fatalf("expected cached script at %s: %v", cachedPath, err)
	}
	if runtime.GOOS != "windows" && cst.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected cached script to be executable, mode=%o", cst.Mode().Perm())
	}

	// Trigger evil traversal hub script -> rejected
	recEvil := sched.TriggerJob("j-evil")
	if recEvil.Status != "failed" || !strings.Contains(recEvil.Error, "Invalid script name") {
		t.Fatalf("expected traversal rejection, got %+v", recEvil)
	}

	// Concurrency forbid test: start j-slow in goroutine, then trigger again while running
	doneSlow := make(chan CronExecutionRecord, 1)
	go func() {
		doneSlow <- sched.TriggerJob("j-slow")
	}()
	time.Sleep(100 * time.Millisecond)
	recSkip := sched.TriggerJob("j-slow")
	if recSkip.Status != "skipped" {
		t.Fatalf("expected overlapping run to be skipped, got %+v", recSkip)
	}
	recSlow := <-doneSlow
	if recSlow.Status != "completed" {
		t.Fatalf("expected first slow run to complete, got %+v", recSlow)
	}

	// Verify history.json exists and has records
	rawHist, err := os.ReadFile(historyFile)
	if err != nil {
		t.Fatalf("history.json missing: %v", err)
	}
	var parsedHist []CronExecutionRecord
	if err := json.Unmarshal(rawHist, &parsedHist); err != nil || len(parsedHist) < 4 {
		t.Fatalf("unexpected history.json: err=%v len=%d", err, len(parsedHist))
	}

	mu.Lock()
	repCount := len(reports)
	mu.Unlock()
	if repCount < 4 {
		t.Fatalf("expected >=4 OnReport calls, got %d", repCount)
	}
}

func TestCronHandlerControls(t *testing.T) {
	dir := t.TempDir()
	tm := NewTaskManager("", false)
	defer tm.Shutdown()

	sched := NewCronScheduler(CronSchedulerOptions{
		StorageFile: filepath.Join(dir, "cron.json"),
		HistoryFile: filepath.Join(dir, "history.json"),
		CacheDir:    filepath.Join(dir, "cache"),
		TaskManager: tm,
	})
	sched.Start()
	defer sched.Stop()

	var mu sync.Mutex
	var sent []map[string]any
	send := func(msg map[string]any, id string) {
		mu.Lock()
		sent = append(sent, msg)
		mu.Unlock()
	}

	// cron_sync
	HandleCronControl(map[string]any{
		"type":           "cron_sync",
		"serverTimezone": "UTC",
		"jobs": []any{
			map[string]any{
				"id":          "h1",
				"name":        "handler-job",
				"cron":        "*/10 * * * *",
				"source":      "command",
				"command":     "echo handler-ok",
				"concurrency": "forbid",
				"status":      "active",
			},
		},
	}, sched, send)

	// cron_list
	HandleCronControl(map[string]any{
		"type":      "cron_list",
		"requestId": "req-list",
	}, sched, send)

	// cron_trigger
	HandleCronControl(map[string]any{
		"type":      "cron_trigger",
		"requestId": "req-trig",
		"jobId":     "h1",
	}, sched, send)

	// cron_history
	HandleCronControl(map[string]any{
		"type":      "cron_history",
		"requestId": "req-hist",
		"jobId":     "h1",
		"limit":     5,
	}, sched, send)

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 4 {
		t.Fatalf("expected 4 control responses, got %d: %+v", len(sent), sent)
	}
	if sent[0]["type"] != "cron_sync_res" || sent[0]["success"] != true {
		t.Fatalf("unexpected sync res: %+v", sent[0])
	}
	if sent[1]["type"] != "cron_list_res" || sent[1]["requestId"] != "req-list" {
		t.Fatalf("unexpected list res: %+v", sent[1])
	}
	if sent[2]["type"] != "cron_trigger_res" || sent[2]["success"] != true {
		t.Fatalf("unexpected trigger res: %+v", sent[2])
	}
	if sent[3]["type"] != "cron_history_res" || sent[3]["requestId"] != "req-hist" {
		t.Fatalf("unexpected history res: %+v", sent[3])
	}
}

func TestCronTimerReplaceAndAllowUniqueIDs(t *testing.T) {
	dir := t.TempDir()
	tm := NewTaskManager(filepath.Join(dir, "tasks"), false)
	defer tm.Shutdown()

	sched := NewCronScheduler(CronSchedulerOptions{
		StorageFile: filepath.Join(dir, "cron.json"),
		HistoryFile: filepath.Join(dir, "history.json"),
		CacheDir:    filepath.Join(dir, "cache"),
		TaskManager: tm,
	})
	printCmd, printEnv := testPrintCmd("ok")
	sched.SyncJobs([]CronJobConfig{{
		ID:          "allow-job",
		Name:        "allow-job",
		Cron:        "* * * * *",
		Source:      "command",
		Command:     printCmd,
		Env:         printEnv,
		Concurrency: "allow",
		Status:      "active",
	}}, "UTC")
	r1 := sched.TriggerJob("allow-job")
	r2 := sched.TriggerJob("allow-job")
	if r1.ExecutionID == r2.ExecutionID {
		t.Fatalf("expected distinct executionIDs for concurrent allow runs, both=%q", r1.ExecutionID)
	}
}
