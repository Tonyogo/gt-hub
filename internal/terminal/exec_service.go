package terminal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
)

type ScriptContentLoader func(name string) (string, error)

type StartExecutionOptions struct {
	Command    string
	ScriptName string
	ScriptArgs []string
	Cwd        string
	TimeoutMs  int
	WaitMs     int
	Env        map[string]string
	Stdin      string
	HasStdin   bool
	Callback   *CallbackConfig
}

type pendingCallbackIntent struct {
	hostID       string
	command      string
	cwd          string
	timeoutMs    int
	callback     CallbackConfig
	waitMs       int
	finishedData map[string]any
}

type ExecService struct {
	hm           *HostManager
	logs         *LogService
	callbacks    *ExecCallbackService
	scriptLoader ScriptContentLoader

	mu                  sync.Mutex
	loggedFinishedTasks map[string]struct{}
	loggedOrder         []string
	taskWaiters         map[string]chan map[string]any
	callbackIntents     map[string]*pendingCallbackIntent
}

func NewExecService(hm *HostManager, logs *LogService, callbacks *ExecCallbackService, loader ScriptContentLoader) *ExecService {
	if callbacks != nil && logs != nil {
		callbacks.SetLogService(logs)
	}
	return &ExecService{
		hm:                  hm,
		logs:                logs,
		callbacks:           callbacks,
		scriptLoader:        loader,
		loggedFinishedTasks: make(map[string]struct{}),
		taskWaiters:         make(map[string]chan map[string]any),
		callbackIntents:     make(map[string]*pendingCallbackIntent),
	}
}

func quoteShellArg(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

func (s *ExecService) markTaskLogged(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.loggedFinishedTasks[key]; exists {
		return false
	}
	s.loggedFinishedTasks[key] = struct{}{}
	s.loggedOrder = append(s.loggedOrder, key)
	if len(s.loggedOrder) > 2000 {
		oldest := s.loggedOrder[0]
		s.loggedOrder = s.loggedOrder[1:]
		delete(s.loggedFinishedTasks, oldest)
	}
	return true
}

func (s *ExecService) StartExecution(ctx context.Context, hostID string, opts StartExecutionOptions) map[string]any {
	trimmedHost := strings.TrimSpace(hostID)
	if trimmedHost == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}

	trimmedCmd := strings.TrimSpace(opts.Command)
	if trimmedCmd == "" && strings.TrimSpace(opts.ScriptName) != "" {
		if s.scriptLoader == nil {
			return map[string]any{"success": false, "error": "Failed to load script: script loader unavailable"}
		}
		content, err := s.scriptLoader(strings.TrimSpace(opts.ScriptName))
		if err != nil {
			return map[string]any{"success": false, "error": err.Error()}
		}
		var argsPart []string
		for _, a := range opts.ScriptArgs {
			argsPart = append(argsPart, quoteShellArg(a))
		}
		trimmedCmd = fmt.Sprintf("sh -c %s %s", quoteShellArg(content), quoteShellArg(strings.TrimSpace(opts.ScriptName)))
		if len(argsPart) > 0 {
			trimmedCmd += " " + strings.Join(argsPart, " ")
		}
	}

	if trimmedCmd == "" {
		return map[string]any{"success": false, "error": "command is required"}
	}

	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	taskID := fmt.Sprintf("task-%d-%s", time.Now().UnixMilli(), hex.EncodeToString(rnd[:]))

	timeoutMs := opts.TimeoutMs
	if timeoutMs == 0 {
		timeoutMs = 300000
	}
	if timeoutMs < 1000 {
		timeoutMs = 1000
	} else if timeoutMs > 3600000 {
		timeoutMs = 3600000
	}

	clampedWaitMs := 0
	if opts.WaitMs > 0 {
		clampedWaitMs = opts.WaitMs
		if clampedWaitMs > 60000 {
			clampedWaitMs = 60000
		}
	}

	var waiterCh chan map[string]any
	if clampedWaitMs > 0 || opts.Callback != nil {
		s.mu.Lock()
		if clampedWaitMs > 0 {
			waiterCh = make(chan map[string]any, 1)
			s.taskWaiters[taskID] = waiterCh
		}
		if opts.Callback != nil {
			s.callbackIntents[taskID] = &pendingCallbackIntent{
				hostID:    trimmedHost,
				command:   trimmedCmd,
				cwd:       opts.Cwd,
				timeoutMs: timeoutMs,
				callback:  *opts.Callback,
				waitMs:    clampedWaitMs,
			}
		}
		s.mu.Unlock()
	}

	needsFinishOutput := clampedWaitMs > 0 || opts.Callback != nil
	payload := map[string]any{
		"action":              "start",
		"taskId":              taskID,
		"command":             trimmedCmd,
		"timeoutMs":           timeoutMs,
		"env":                 opts.Env,
		"includeFinishOutput": needsFinishOutput,
	}
	if opts.Cwd != "" {
		payload["cwd"] = strings.TrimSpace(opts.Cwd)
	}
	if opts.HasStdin || opts.Stdin != "" {
		payload["stdin"] = opts.Stdin
	}
	if clampedWaitMs == 0 && opts.Callback != nil {
		payload["finishMaxOutputBytes"] = opts.Callback.MaxOutputBytes
	}

	res := s.hm.SendCmdRPC(ctx, trimmedHost, payload, 30*time.Second)
	ok, _ := res["success"].(bool)
	data, _ := res["data"].(map[string]any)
	if !ok || data == nil {
		s.mu.Lock()
		if clampedWaitMs > 0 {
			delete(s.taskWaiters, taskID)
		}
		delete(s.callbackIntents, taskID)
		s.mu.Unlock()
		errMsg, _ := res["error"].(string)
		if errMsg == "" {
			errMsg = "Failed to start command on agent"
		}
		if s.logs != nil {
			s.logs.AddLog("error", fmt.Sprintf("[Exec] Failed to start command on [%s]: %s (cmd: %s)", trimmedHost, errMsg, trimmedCmd))
		}
		return map[string]any{"success": false, "error": errMsg}
	}

	effectiveTaskID := taskID
	if t, _ := data["taskId"].(string); t != "" {
		effectiveTaskID = t
	}
	if effectiveTaskID != taskID {
		s.mu.Lock()
		if clampedWaitMs > 0 {
			delete(s.taskWaiters, taskID)
			s.taskWaiters[effectiveTaskID] = waiterCh
		}
		if intent, exists := s.callbackIntents[taskID]; exists {
			delete(s.callbackIntents, taskID)
			s.callbackIntents[effectiveTaskID] = intent
		}
		s.mu.Unlock()
	}

	if s.logs != nil {
		cwdLog := ""
		if opts.Cwd != "" {
			cwdLog = ", cwd: " + strings.TrimSpace(opts.Cwd)
		}
		s.logs.AddLog("info", fmt.Sprintf("[Exec] Started task %s on [%s]: %s (timeout: %dms%s)", effectiveTaskID, trimmedHost, trimmedCmd, timeoutMs, cwdLog))
	}

	registerCallbackOrReplay := func() bool {
		if opts.Callback == nil || s.callbacks == nil {
			return false
		}
		cwdStr, _ := data["cwd"].(string)
		if cwdStr == "" {
			cwdStr = opts.Cwd
		}
		var startTime int64
		if st, ok := numVal(data["startTime"]); ok {
			startTime = int64(st)
		}
		s.mu.Lock()
		intent := s.callbackIntents[effectiveTaskID]
		var earlyFinish map[string]any
		if intent != nil {
			earlyFinish = intent.finishedData
			delete(s.callbackIntents, effectiveTaskID)
		}
		s.mu.Unlock()
		s.callbacks.RegisterCallback(effectiveTaskID, trimmedHost, trimmedCmd, cwdStr, startTime, timeoutMs, *opts.Callback)
		if earlyFinish != nil {
			s.callbacks.HandleTaskFinished(trimmedHost, earlyFinish)
		}
		return true
	}

	if clampedWaitMs > 0 {
		waitTimer := time.NewTimer(time.Duration(clampedWaitMs) * time.Millisecond)
		defer waitTimer.Stop()

		select {
		case finished := <-waiterCh:
			s.mu.Lock()
			delete(s.taskWaiters, effectiveTaskID)
			delete(s.callbackIntents, effectiveTaskID)
			s.mu.Unlock()

			out := map[string]any{
				"success":    true,
				"completed":  true,
				"taskId":     effectiveTaskID,
				"hostId":     trimmedHost,
				"command":    trimmedCmd,
				"cwd":        firstNonEmpty(finished["cwd"], opts.Cwd),
				"status":     finished["status"],
				"exitCode":   finished["exitCode"],
				"stdout":     firstNonEmptyStr(finished["stdout"]),
				"stderr":     firstNonEmptyStr(finished["stderr"]),
				"output":     firstNonEmptyStr(finished["output"]),
				"totalBytes": finished["totalBytes"],
				"durationMs": finished["durationMs"],
				"startTime":  firstNonNil(finished["startTime"], data["startTime"]),
				"endTime":    firstNonNil(finished["endTime"], time.Now().UnixMilli()),
			}
			if opts.Callback != nil {
				out["callbackRegistered"] = false
				out["callbackSkippedReason"] = "completed_within_wait"
			}
			return out

		case <-ctx.Done():
			s.mu.Lock()
			delete(s.taskWaiters, effectiveTaskID)
			delete(s.callbackIntents, effectiveTaskID)
			s.mu.Unlock()
			return map[string]any{
				"success": false,
				"taskId":  effectiveTaskID,
				"hostId":  trimmedHost,
				"error":   ctx.Err().Error(),
			}

		case <-waitTimer.C:
			s.mu.Lock()
			delete(s.taskWaiters, effectiveTaskID)
			s.mu.Unlock()

			out := map[string]any{
				"success":   true,
				"completed": false,
				"taskId":    effectiveTaskID,
				"hostId":    trimmedHost,
			}
			for k, v := range data {
				out[k] = v
			}
			if registerCallbackOrReplay() {
				out["callbackRegistered"] = true
			}
			return out
		}
	}

	out := map[string]any{
		"success": true,
		"taskId":  effectiveTaskID,
		"hostId":  trimmedHost,
	}
	for k, v := range data {
		out[k] = v
	}
	if registerCallbackOrReplay() {
		out["callbackRegistered"] = true
	}
	return out
}

func firstNonEmpty(a any, b string) any {
	if s, ok := a.(string); ok && s != "" {
		return s
	}
	return b
}

func firstNonEmptyStr(a any) string {
	s, _ := a.(string)
	return s
}

func firstNonNil(a any, b any) any {
	if a != nil {
		return a
	}
	return b
}

func (s *ExecService) GetExecutionStatus(ctx context.Context, hostID, taskID string, offset int) map[string]any {
	trimmedHost := strings.TrimSpace(hostID)
	trimmedTask := strings.TrimSpace(taskID)
	if trimmedHost == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}
	if trimmedTask == "" {
		return map[string]any{"success": false, "error": "taskId is required"}
	}
	if offset < 0 {
		offset = 0
	}

	res := s.hm.SendCmdRPC(ctx, trimmedHost, map[string]any{
		"action": "poll",
		"taskId": trimmedTask,
		"offset": offset,
	}, 30*time.Second)

	ok, _ := res["success"].(bool)
	data, _ := res["data"].(map[string]any)
	if ok && data != nil {
		if status, _ := data["status"].(string); status != "" && status != "running" {
			key := trimmedHost + ":" + trimmedTask
			if s.markTaskLogged(key) && s.logs != nil {
				level := "warn"
				if status == "completed" {
					level = "info"
				} else if ec, hasEC := numVal(data["exitCode"]); hasEC && ec == 0 {
					level = "info"
				}
				s.logs.AddLog(level, fmt.Sprintf("[Exec] Task %s on [%s] finished: status=%s, exitCode=%v, duration=%vms", trimmedTask, trimmedHost, status, data["exitCode"], data["durationMs"]))
			}
		}
		out := map[string]any{
			"success": true,
			"hostId":  trimmedHost,
		}
		for k, v := range data {
			out[k] = v
		}
		return out
	}

	errMsg, _ := res["error"].(string)
	if errMsg == "" {
		errMsg = "Failed to poll command status from agent"
	}
	return map[string]any{"success": false, "error": errMsg}
}

func (s *ExecService) KillExecution(ctx context.Context, hostID, taskID, signal string) map[string]any {
	trimmedHost := strings.TrimSpace(hostID)
	trimmedTask := strings.TrimSpace(taskID)
	if trimmedHost == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}
	if trimmedTask == "" {
		return map[string]any{"success": false, "error": "taskId is required"}
	}
	sig := "SIGTERM"
	if signal == "SIGKILL" {
		sig = "SIGKILL"
	}

	res := s.hm.SendCmdRPC(ctx, trimmedHost, map[string]any{
		"action": "kill",
		"taskId": trimmedTask,
		"signal": sig,
	}, 30*time.Second)

	if s.logs != nil {
		s.logs.AddLog("warn", fmt.Sprintf("[Exec] Sent kill signal %s to task %s on [%s]", sig, trimmedTask, trimmedHost))
	}
	if ok, _ := res["success"].(bool); ok {
		msg := "Kill signal sent to task"
		if data, _ := res["data"].(map[string]any); data != nil {
			if m, _ := data["message"].(string); m != "" {
				msg = m
			}
		}
		return map[string]any{
			"success": true,
			"taskId":  trimmedTask,
			"status":  "killed",
			"message": msg,
		}
	}
	errMsg, _ := res["error"].(string)
	if errMsg == "" {
		errMsg = "Failed to kill command on agent"
	}
	return map[string]any{"success": false, "error": errMsg}
}

func (s *ExecService) ListExecutions(ctx context.Context, hostID string, limit int) map[string]any {
	trimmedHost := strings.TrimSpace(hostID)
	if trimmedHost == "" {
		return map[string]any{"success": false, "error": "hostId is required"}
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	res := s.hm.SendCmdRPC(ctx, trimmedHost, map[string]any{
		"action": "list",
		"limit":  limit,
	}, 30*time.Second)

	if ok, _ := res["success"].(bool); ok {
		if data, _ := res["data"].(map[string]any); data != nil {
			tasks := data["tasks"]
			if tasks == nil {
				tasks = []any{}
			}
			return map[string]any{
				"success": true,
				"hostId":  trimmedHost,
				"tasks":   tasks,
			}
		}
	}
	errMsg, _ := res["error"].(string)
	if errMsg == "" {
		errMsg = "Failed to list tasks from agent"
	}
	return map[string]any{"success": false, "error": errMsg}
}

func (s *ExecService) HandleAgentTaskFinished(hostID string, data map[string]any) {
	if hostID == "" || data == nil {
		return
	}
	trimmedHost := strings.TrimSpace(hostID)
	trimmedTask, _ := data["taskId"].(string)
	trimmedTask = strings.TrimSpace(trimmedTask)
	if trimmedTask == "" {
		return
	}

	key := trimmedHost + ":" + trimmedTask
	if s.markTaskLogged(key) && s.logs != nil {
		status, _ := data["status"].(string)
		level := "warn"
		if status == "completed" {
			level = "info"
		} else if ec, hasEC := numVal(data["exitCode"]); hasEC && ec == 0 {
			level = "info"
		}
		s.logs.AddLog(level, fmt.Sprintf("[Exec] Task %s on [%s] finished: status=%s, exitCode=%v, duration=%vms", trimmedTask, trimmedHost, status, data["exitCode"], data["durationMs"]))
	}

	s.mu.Lock()
	ch := s.taskWaiters[trimmedTask]
	if ch != nil {
		delete(s.taskWaiters, trimmedTask)
	}
	intent := s.callbackIntents[trimmedTask]
	if intent != nil && ch == nil {
		intent.finishedData = data
	}
	s.mu.Unlock()

	if ch != nil {
		select {
		case ch <- data:
		default:
		}
		return
	}

	if intent != nil {
		return
	}

	if s.callbacks != nil {
		s.callbacks.HandleTaskFinished(trimmedHost, data)
	}
}
