package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Tonyogo/gt-hub/internal/version"
)

type Engine struct {
	adapter BackendAdapter
	policy  *SecurityPolicy
}

func NewEngine(adapter BackendAdapter, policy *SecurityPolicy) *Engine {
	return &Engine{
		adapter: adapter,
		policy:  policy,
	}
}

func (e *Engine) HandleRawLine(ctx context.Context, line string) (string, bool) {
	if strings.TrimSpace(line) == "" {
		return "", false
	}
	var parsed any
	if err := json.Unmarshal([]byte(line), &parsed); err != nil {
		resp := JsonRpcResponse{
			Jsonrpc: "2.0",
			ID:      nil,
			Error:   &JsonRpcError{Code: -32700, Message: "Parse error"},
		}
		b, _ := json.Marshal(resp)
		return string(b), true
	}
	res := e.HandleMessage(ctx, parsed)
	if res == nil {
		return "", false
	}
	b, _ := json.Marshal(res)
	return string(b), true
}

func (e *Engine) HandleMessage(ctx context.Context, payload any) any {
	if batch, ok := payload.([]any); ok {
		if len(batch) == 0 {
			return JsonRpcResponse{
				Jsonrpc: "2.0",
				ID:      nil,
				Error:   &JsonRpcError{Code: -32600, Message: "Invalid Request: empty batch"},
			}
		}
		responses := make([]JsonRpcResponse, 0, len(batch))
		for _, item := range batch {
			if r := e.handleSingleMessage(ctx, item); r != nil {
				responses = append(responses, *r)
			}
		}
		if len(responses) == 0 {
			return nil
		}
		return responses
	}
	res := e.handleSingleMessage(ctx, payload)
	if res == nil {
		return nil
	}
	return res
}

func (e *Engine) handleSingleMessage(ctx context.Context, msg any) *JsonRpcResponse {
	raw, ok := msg.(map[string]any)
	if !ok || raw == nil {
		return &JsonRpcResponse{
			Jsonrpc: "2.0",
			ID:      nil,
			Error:   &JsonRpcError{Code: -32600, Message: "Invalid Request: payload must be an object"},
		}
	}

	id, hasID := raw["id"]
	isNotification := !hasID

	if jv, _ := raw["jsonrpc"].(string); jv != "2.0" {
		if isNotification {
			return nil
		}
		return &JsonRpcResponse{
			Jsonrpc: "2.0",
			ID:      id,
			Error:   &JsonRpcError{Code: -32600, Message: `Invalid Request: jsonrpc must be "2.0"`},
		}
	}

	method, ok := raw["method"].(string)
	if !ok || method == "" {
		if isNotification {
			return nil
		}
		return &JsonRpcResponse{
			Jsonrpc: "2.0",
			ID:      id,
			Error:   &JsonRpcError{Code: -32600, Message: "Invalid Request: method is required"},
		}
	}

	if strings.HasPrefix(method, "notifications/") || isNotification {
		return nil
	}

	switch method {
	case "initialize":
		params, _ := raw["params"].(map[string]any)
		protoVer, _ := params["protocolVersion"].(string)
		if protoVer == "" {
			protoVer = "2024-11-05"
		}
		return &JsonRpcResponse{
			Jsonrpc: "2.0",
			ID:      id,
			Result: map[string]any{
				"protocolVersion": protoVer,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{
					"name":    "gt-mcp",
					"version": version.Get().Version,
				},
			},
		}
	case "ping":
		return &JsonRpcResponse{
			Jsonrpc: "2.0",
			ID:      id,
			Result:  map[string]any{},
		}
	case "tools/list":
		return &JsonRpcResponse{
			Jsonrpc: "2.0",
			ID:      id,
			Result:  map[string]any{"tools": ListTools(e.policy)},
		}
	case "tools/call":
		params, ok := raw["params"].(map[string]any)
		if !ok || params == nil {
			return &JsonRpcResponse{
				Jsonrpc: "2.0",
				ID:      id,
				Error:   &JsonRpcError{Code: -32602, Message: "Invalid params: name is required"},
			}
		}
		name, ok := params["name"].(string)
		if !ok || name == "" {
			return &JsonRpcResponse{
				Jsonrpc: "2.0",
				ID:      id,
				Error:   &JsonRpcError{Code: -32602, Message: "Invalid params: name is required"},
			}
		}
		args, _ := params["arguments"].(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		callRes := e.executeToolCall(ctx, name, args)
		return &JsonRpcResponse{
			Jsonrpc: "2.0",
			ID:      id,
			Result:  callRes,
		}
	default:
		return &JsonRpcResponse{
			Jsonrpc: "2.0",
			ID:      id,
			Error:   &JsonRpcError{Code: -32601, Message: "Method not found: " + method},
		}
	}
}

func errorToolResult(msg string) ToolCallResult {
	b, _ := json.Marshal(map[string]any{"success": false, "error": msg})
	return ToolCallResult{
		Content: []ToolContent{{Type: "text", Text: string(b)}},
		IsError: true,
	}
}

func jsonToolResult(obj map[string]any, isErr bool) ToolCallResult {
	b, _ := json.MarshalIndent(obj, "", "  ")
	return ToolCallResult{
		Content: []ToolContent{{Type: "text", Text: string(b)}},
		IsError: isErr,
	}
}

func isRawSuccessFalse(m map[string]any) bool {
	if m == nil {
		return false
	}
	b, ok := m["success"].(bool)
	return ok && !b
}

func toIntPtr(v any) *int {
	switch n := v.(type) {
	case float64:
		i := int(n)
		return &i
	case int:
		i := n
		return &i
	case int64:
		i := int(n)
		return &i
	}
	return nil
}

func (e *Engine) maxOutputChars() int {
	if e.policy != nil && e.policy.MaxOutputChars > 0 {
		return e.policy.MaxOutputChars
	}
	return DefaultMaxOutputChars
}

func (e *Engine) executeToolCall(ctx context.Context, name string, args map[string]any) ToolCallResult {
	if _, err := CheckToolPermission(name, e.policy); err != nil {
		return errorToolResult(err.Error())
	}

	if name == "gt_list_nodes" {
		hosts, err := e.adapter.ListNodes(ctx)
		if err != nil {
			return errorToolResult(err.Error())
		}
		permitted := FilterAllowedNodes(hosts, e.policy)
		includeAll, _ := args["all"].(bool)
		var filtered []HostEntry
		if includeAll {
			filtered = permitted
		} else {
			filtered = make([]HostEntry, 0, len(permitted))
			for _, h := range permitted {
				onlineOK := h.Online == nil || *h.Online
				connOK := h.Connected == nil || *h.Connected
				if h.Status == "online" || (h.Status != "offline" && onlineOK && connOK) {
					filtered = append(filtered, h)
				}
			}
		}
		return jsonToolResult(map[string]any{"success": true, "nodes": filtered}, false)
	}

	nodeInput, _ := args["node"].(string)
	if nodeInput == "" {
		return errorToolResult(`Parameter "node" is required.`)
	}
	hosts, err := e.adapter.ListNodes(ctx)
	if err != nil {
		return errorToolResult(err.Error())
	}
	hostID, _, err := ResolveTargetNode(nodeInput, hosts, e.policy)
	if err != nil {
		return errorToolResult(err.Error())
	}

	switch name {
	case "gt_exec":
		cmdStr, _ := args["command"].(string)
		if cmdStr == "" {
			return errorToolResult(`Parameter "command" is required.`)
		}
		waitMsVal := 30000
		if w := toIntPtr(args["waitMs"]); w != nil {
			waitMsVal = *w
		}
		if detach, _ := args["detach"].(bool); detach {
			waitMsVal = 0
		}
		cwd, _ := args["cwd"].(string)
		stdinStr, _ := args["stdin"].(string)
		var envMap map[string]string
		if rawEnv, ok := args["env"].(map[string]any); ok {
			envMap = map[string]string{}
			for k, v := range rawEnv {
				if sv, ok := v.(string); ok {
					envMap[k] = sv
				}
			}
		}
		rawRes, err := e.adapter.StartExec(ctx, hostID, ExecOptions{
			Command:   cmdStr,
			Cwd:       cwd,
			TimeoutMs: toIntPtr(args["timeoutMs"]),
			WaitMs:    &waitMsVal,
			Env:       envMap,
			Stdin:     stdinStr,
		})
		if err != nil {
			return errorToolResult(err.Error())
		}
		if outStr, ok := rawRes["output"].(string); ok {
			txt, trunc, total, nextOff := TruncateText(outStr, e.maxOutputChars(), 0)
			rawRes["output"] = txt
			if trunc {
				rawRes["truncated"] = true
				rawRes["totalChars"] = total
				rawRes["nextOffset"] = nextOff
			}
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_task_list":
		limitVal := 20
		if l := toIntPtr(args["limit"]); l != nil {
			limitVal = *l
		}
		rawRes, err := e.adapter.ListExec(ctx, hostID, &limitVal)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_task_status":
		taskID, _ := args["taskId"].(string)
		if taskID == "" {
			return errorToolResult(`Parameter "taskId" is required.`)
		}
		offsetVal := 0
		if o := toIntPtr(args["offset"]); o != nil && *o >= 0 {
			offsetVal = *o
		}
		rawRes, err := e.adapter.GetExecStatus(ctx, hostID, taskID, &offsetVal)
		if err != nil {
			return errorToolResult(err.Error())
		}
		if outStr, ok := rawRes["output"].(string); ok {
			txt, trunc, total, nextOff := TruncateText(outStr, e.maxOutputChars(), offsetVal)
			rawRes["output"] = txt
			if trunc {
				rawRes["truncated"] = true
				rawRes["totalChars"] = total
				rawRes["nextOffset"] = nextOff
			}
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_task_kill":
		taskID, _ := args["taskId"].(string)
		if taskID == "" {
			return errorToolResult(`Parameter "taskId" is required.`)
		}
		sig, _ := args["signal"].(string)
		if sig == "" {
			sig = "SIGTERM"
		}
		rawRes, err := e.adapter.KillExec(ctx, hostID, taskID, sig)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_list_files":
		targetPath, _ := args["path"].(string)
		rawRes, err := e.adapter.ListFiles(ctx, hostID, targetPath)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_read_file":
		targetPath, _ := args["path"].(string)
		if targetPath == "" {
			return errorToolResult(`Parameter "path" is required.`)
		}
		rawRes, err := e.adapter.ReadFileContent(ctx, hostID, targetPath)
		if err != nil {
			return errorToolResult(err.Error())
		}
		if isRawSuccessFalse(rawRes) {
			return jsonToolResult(rawRes, true)
		}
		if isBin, _ := rawRes["isBinary"].(bool); isBin {
			return errorToolResult("Cannot read binary file as text")
		}

		offset := 0
		if o := toIntPtr(args["offset"]); o != nil && *o >= 0 {
			offset = *o
		}
		var limitPtr *int
		if l := toIntPtr(args["limit"]); l != nil && *l > 0 {
			limitPtr = l
		}
		fullContent, _ := rawRes["content"].(string)
		runes := []rune(fullContent)
		start := offset
		if start > len(runes) {
			start = len(runes)
		}
		end := len(runes)
		if limitPtr != nil && start+*limitPtr < end {
			end = start + *limitPtr
		}
		sliced := string(runes[start:end])

		txt, trunc, total, nextOff := TruncateText(sliced, e.maxOutputChars(), offset)
		rawRes["content"] = txt
		if trunc {
			rawRes["truncated"] = true
			rawRes["totalChars"] = total
			rawRes["nextOffset"] = nextOff
		}
		return jsonToolResult(rawRes, false)

	case "gt_write_file":
		targetPath, _ := args["path"].(string)
		contentVal, hasContent := args["content"]
		if targetPath == "" || !hasContent || contentVal == nil {
			return errorToolResult(`Parameters "path" and "content" are required.`)
		}
		contentStr, ok := contentVal.(string)
		if !ok {
			b, _ := json.Marshal(contentVal)
			contentStr = string(b)
		}
		rawRes, err := e.adapter.SaveFileContent(ctx, hostID, targetPath, contentStr)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_mkdir":
		parentPath, _ := args["path"].(string)
		dirName, _ := args["dirName"].(string)
		if parentPath == "" || dirName == "" {
			return errorToolResult(`Parameters "path" and "dirName" are required.`)
		}
		rawRes, err := e.adapter.CreateDirectory(ctx, hostID, parentPath, dirName)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_delete_file":
		targetPath, _ := args["path"].(string)
		if targetPath == "" {
			return errorToolResult(`Parameter "path" is required.`)
		}
		rawRes, err := e.adapter.DeleteItem(ctx, hostID, targetPath)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_rename_file":
		oldPath, _ := args["oldPath"].(string)
		newPath, _ := args["newPath"].(string)
		if oldPath == "" || newPath == "" {
			return errorToolResult(`Parameters "oldPath" and "newPath" are required.`)
		}
		rawRes, err := e.adapter.RenameFile(ctx, hostID, oldPath, newPath)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_cron_list":
		rawRes, err := e.adapter.ListCronJobs(ctx, hostID)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_cron_add":
		jobName, _ := args["name"].(string)
		cronExpr, _ := args["cron"].(string)
		cmdStr, _ := args["command"].(string)
		if jobName == "" || cronExpr == "" || cmdStr == "" {
			return errorToolResult(`Parameters "name", "cron", and "command" are required.`)
		}
		body := map[string]any{
			"name":    jobName,
			"cron":    cronExpr,
			"command": cmdStr,
		}
		for _, k := range []string{"cwd", "timeoutMs", "concurrency", "paused"} {
			if v, ok := args[k]; ok && v != nil {
				body[k] = v
			}
		}
		rawRes, err := e.adapter.AddCronJob(ctx, hostID, body)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_cron_update":
		jobID, _ := args["jobId"].(string)
		if jobID == "" {
			return errorToolResult(`Parameter "jobId" is required.`)
		}
		body := map[string]any{}
		for _, k := range []string{"status", "name", "cron", "command", "cwd", "timeoutMs", "concurrency"} {
			if v, ok := args[k]; ok && v != nil {
				body[k] = v
			}
		}
		rawRes, err := e.adapter.UpdateCronJob(ctx, hostID, jobID, body)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_cron_delete":
		jobID, _ := args["jobId"].(string)
		if jobID == "" {
			return errorToolResult(`Parameter "jobId" is required.`)
		}
		rawRes, err := e.adapter.DeleteCronJob(ctx, hostID, jobID)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_cron_run":
		jobID, _ := args["jobId"].(string)
		if jobID == "" {
			return errorToolResult(`Parameter "jobId" is required.`)
		}
		rawRes, err := e.adapter.TriggerCronJob(ctx, hostID, jobID)
		if err != nil {
			return errorToolResult(err.Error())
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	case "gt_cron_logs":
		jobID, _ := args["jobId"].(string)
		if jobID == "" {
			return errorToolResult(`Parameter "jobId" is required.`)
		}
		offsetVal := 0
		if o := toIntPtr(args["offset"]); o != nil && *o >= 0 {
			offsetVal = *o
		}
		rawRes, err := e.adapter.GetCronJobLogs(ctx, hostID, jobID, &offsetVal)
		if err != nil {
			return errorToolResult(err.Error())
		}
		if outStr, ok := rawRes["output"].(string); ok {
			txt, trunc, total, nextOff := TruncateText(outStr, e.maxOutputChars(), offsetVal)
			rawRes["output"] = txt
			if trunc {
				rawRes["truncated"] = true
				rawRes["totalChars"] = total
				rawRes["nextOffset"] = nextOff
			}
		}
		return jsonToolResult(rawRes, isRawSuccessFalse(rawRes))

	default:
		return errorToolResult("Unhandled tool: " + name)
	}
}
