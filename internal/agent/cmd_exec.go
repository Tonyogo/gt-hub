package agent

import (
	"fmt"
	"strings"
)

func HandleCmdExec(control map[string]any, tm *TaskManager, sendControl func(map[string]any, string)) {
	reqID := strVal(control, "reqId")
	action := strVal(control, "action")
	taskID := strVal(control, "taskId")

	reply := func(success bool, data any, errMsg string) {
		if sendControl == nil {
			return
		}
		var errField any
		if errMsg != "" {
			errField = errMsg
		}
		pktID := reqID
		if pktID == "" {
			pktID = taskID
		}
		sendControl(map[string]any{
			"type":    "cmd_exec_res",
			"reqId":   reqID,
			"taskId":  taskID,
			"success": success,
			"data":    data,
			"error":   errField,
		}, pktID)
	}

	if tm == nil {
		reply(false, nil, "TaskManager is not initialized")
		return
	}
	if taskID != "" {
		if err := validateTaskID(taskID); err != nil {
			reply(false, nil, err.Error())
			return
		}
	}

	switch action {
	case "start":
		command := strVal(control, "command")
		cwd := strVal(control, "cwd")
		timeoutMs := 300000
		if rawTO, ok := int64Val(control, "timeoutMs"); ok {
			timeoutMs = int(rawTO)
		}
		envMap := map[string]string{}
		if rawEnv, ok := control["env"].(map[string]any); ok {
			for k, v := range rawEnv {
				if v != nil {
					envMap[k] = fmt.Sprint(v)
				}
			}
		} else if rawEnvStr, ok := control["env"].(map[string]string); ok {
			envMap = rawEnvStr
		}

		stdin, hasStdin := control["stdin"].(string)
		includeFinishOut := true
		if flag, ok := boolVal(control, "includeFinishOutput"); ok {
			includeFinishOut = flag
		}
		finishMaxBytes := 0
		if maxB, ok := int64Val(control, "finishMaxOutputBytes"); ok && maxB > 0 {
			finishMaxBytes = int(maxB)
		}

		onFinish := func(ev TaskFinishedEvent) {
			if sendControl == nil {
				return
			}
			var exitAny any
			if ev.ExitCode != nil {
				exitAny = *ev.ExitCode
			}
			sendControl(map[string]any{
				"type":       "cmd_task_finished",
				"taskId":     ev.TaskID,
				"command":    ev.Command,
				"cwd":        ev.Cwd,
				"status":     ev.Status,
				"exitCode":   exitAny,
				"startTime":  ev.StartTime,
				"endTime":    ev.EndTime,
				"durationMs": ev.DurationMs,
				"stdout":     ev.Stdout,
				"stderr":     ev.Stderr,
				"output":     ev.Output,
				"totalBytes": ev.TotalBytes,
			}, ev.TaskID)
		}

		res, err := tm.StartTask(TaskStartOpts{
			TaskID:               taskID,
			Command:              command,
			Cwd:                  cwd,
			TimeoutMs:            timeoutMs,
			Env:                  envMap,
			Stdin:                stdin,
			HasStdin:             hasStdin,
			OnFinish:             onFinish,
			IncludeFinishOutput:  includeFinishOut,
			FinishMaxOutputBytes: finishMaxBytes,
		})
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		if ok, _ := res["success"].(bool); ok {
			reply(true, res, "")
		} else {
			errText, _ := res["error"].(string)
			reply(false, nil, errText)
		}

	case "poll", "status", "stream":
		offset := 0
		if off, ok := int64Val(control, "offset"); ok && off > 0 {
			offset = int(off)
		}
		res, err := tm.GetTask(taskID, offset)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		if ok, _ := res["success"].(bool); ok {
			reply(true, res, "")
		} else {
			errText, _ := res["error"].(string)
			reply(false, nil, errText)
		}

	case "kill":
		sig := strings.TrimSpace(strVal(control, "signal"))
		if sig == "" {
			sig = "SIGTERM"
		}
		res, err := tm.KillTask(taskID, sig)
		if err != nil {
			reply(false, nil, err.Error())
			return
		}
		if ok, _ := res["success"].(bool); ok {
			reply(true, res, "")
		} else {
			errText, _ := res["error"].(string)
			reply(false, nil, errText)
		}

	case "list":
		limit := 20
		if l, ok := int64Val(control, "limit"); ok && l > 0 {
			limit = int(l)
		}
		res := tm.ListTasks(limit)
		reply(true, res, "")

	default:
		reply(false, nil, fmt.Sprintf("Unknown cmd_exec action: %s", action))
	}
}
