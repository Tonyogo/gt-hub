package mcp

var mcpTools = []ToolDefinition{
	// 1. Cluster Nodes
	{
		Name:        "gt_list_nodes",
		Description: "List registered agent nodes (all: false by default for online-only; filtered by allowedNodes if configured).",
		ReadOnly:    true,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"all": map[string]any{
					"type":        "boolean",
					"description": "Include offline nodes if true (default: false)",
				},
			},
		},
		Annotations: map[string]any{"readOnly": true, "destructive": false},
	},
	// 2. Command & Task Execution
	{
		Name:        "gt_exec",
		Description: "Execute a shell command on node. Defaults to synchronous wait (waitMs: 30000); if detach: true, sets waitMs: 0 and returns taskId immediately.",
		ReadOnly:    false,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node": map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"command": map[string]any{"type": "string", "description": "Shell command string to execute"},
				"cwd": map[string]any{"type": "string", "description": "Working directory on target host"},
				"env": map[string]any{
					"type":                 "object",
					"additionalProperties": map[string]any{"type": "string"},
					"description":          "Custom environment variables",
				},
				"stdin":     map[string]any{"type": "string", "description": "Optional initial standard input"},
				"timeoutMs": map[string]any{"type": "integer", "description": "Hard execution timeout in milliseconds (default: 300000)"},
				"waitMs":    map[string]any{"type": "integer", "description": "Time to wait for completion in milliseconds (default: 30000)"},
				"detach":    map[string]any{"type": "boolean", "description": "If true, runs in background and returns taskId immediately"},
			},
			"required": []string{"node", "command"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": false},
	},
	{
		Name:        "gt_task_list",
		Description: "List recent execution tasks on node (default limit: 20).",
		ReadOnly:    true,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":  map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"limit": map[string]any{"type": "integer", "description": "Max number of tasks to return (default: 20)"},
			},
			"required": []string{"node"},
		},
		Annotations: map[string]any{"readOnly": true, "destructive": false},
	},
	{
		Name:        "gt_task_status",
		Description: "Get task status, exit code, and incremental output starting at byte/char offset.",
		ReadOnly:    true,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":   map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"taskId": map[string]any{"type": "string", "description": "Task ID returned by gt_exec"},
				"offset": map[string]any{"type": "integer", "description": "Character/byte offset for streaming incremental output (default: 0)"},
			},
			"required": []string{"node", "taskId"},
		},
		Annotations: map[string]any{"readOnly": true, "destructive": false},
	},
	{
		Name:        "gt_task_kill",
		Description: "Terminate a running task on node (default signal SIGTERM).",
		ReadOnly:    false,
		Destructive: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":   map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"taskId": map[string]any{"type": "string", "description": "Task ID to terminate"},
				"signal": map[string]any{"type": "string", "description": "Signal to send (default: SIGTERM)"},
			},
			"required": []string{"node", "taskId"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": true},
	},
	// 3. Remote File Management
	{
		Name:        "gt_list_files",
		Description: "List directory entries on node.",
		ReadOnly:    true,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node": map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"path": map[string]any{"type": "string", "description": "Target directory path on remote host (defaults to agent root/home)"},
			},
			"required": []string{"node"},
		},
		Annotations: map[string]any{"readOnly": true, "destructive": false},
	},
	{
		Name:        "gt_read_file",
		Description: "Read text file content from node with optional character offset and limit.",
		ReadOnly:    true,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":   map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"path":   map[string]any{"type": "string", "description": "Target file path on remote host"},
				"offset": map[string]any{"type": "integer", "description": "Starting character offset for reading (default: 0)"},
				"limit":  map[string]any{"type": "integer", "description": "Max characters to read"},
			},
			"required": []string{"node", "path"},
		},
		Annotations: map[string]any{"readOnly": true, "destructive": false},
	},
	{
		Name:        "gt_write_file",
		Description: "Write or overwrite text file content on node.",
		ReadOnly:    false,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":    map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"path":    map[string]any{"type": "string", "description": "Target file path on remote host"},
				"content": map[string]any{"type": "string", "description": "Text content to write"},
			},
			"required": []string{"node", "path", "content"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": false},
	},
	{
		Name:        "gt_mkdir",
		Description: "Create a new directory dirName inside path on node.",
		ReadOnly:    false,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":    map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"path":    map[string]any{"type": "string", "description": "Parent directory path on remote host"},
				"dirName": map[string]any{"type": "string", "description": "Name of directory to create"},
			},
			"required": []string{"node", "path", "dirName"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": false},
	},
	{
		Name:        "gt_delete_file",
		Description: "Delete a file or directory at path on node.",
		ReadOnly:    false,
		Destructive: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node": map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"path": map[string]any{"type": "string", "description": "Target file or directory path to delete"},
			},
			"required": []string{"node", "path"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": true},
	},
	{
		Name:        "gt_rename_file",
		Description: "Rename or move a file/directory from oldPath to newPath on node.",
		ReadOnly:    false,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":    map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"oldPath": map[string]any{"type": "string", "description": "Source path on remote host"},
				"newPath": map[string]any{"type": "string", "description": "Destination path on remote host"},
			},
			"required": []string{"node", "oldPath", "newPath"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": false},
	},
	// 4. Distributed Cron Management
	{
		Name:        "gt_cron_list",
		Description: "List scheduled cron jobs on node.",
		ReadOnly:    true,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node": map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
			},
			"required": []string{"node"},
		},
		Annotations: map[string]any{"readOnly": true, "destructive": false},
	},
	{
		Name:        "gt_cron_add",
		Description: "Create a scheduled cron job on node.",
		ReadOnly:    false,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":        map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"name":        map[string]any{"type": "string", "description": "Descriptive job name"},
				"cron":        map[string]any{"type": "string", "description": `Standard 5-segment cron expression (e.g. "*/5 * * * *")`},
				"command":     map[string]any{"type": "string", "description": "Shell command string to execute"},
				"cwd":         map[string]any{"type": "string", "description": "Working directory for execution"},
				"timeoutMs":   map[string]any{"type": "integer", "description": "Execution timeout in ms (default: 60000)"},
				"concurrency": map[string]any{"type": "string", "enum": []string{"forbid", "allow"}, "description": "Concurrency policy (default: forbid)"},
				"paused":      map[string]any{"type": "boolean", "description": "Whether the job is initially paused (default: false)"},
			},
			"required": []string{"node", "name", "cron", "command"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": false},
	},
	{
		Name:        "gt_cron_update",
		Description: "Update or pause/resume an existing cron job on node.",
		ReadOnly:    false,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":        map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"jobId":       map[string]any{"type": "string", "description": "Cron job ID"},
				"status":      map[string]any{"type": "string", "enum": []string{"active", "paused"}, "description": "Set status to active or paused"},
				"name":        map[string]any{"type": "string", "description": "Updated job name"},
				"cron":        map[string]any{"type": "string", "description": "Updated cron expression"},
				"command":     map[string]any{"type": "string", "description": "Updated command"},
				"cwd":         map[string]any{"type": "string", "description": "Updated working directory"},
				"timeoutMs":   map[string]any{"type": "integer", "description": "Updated timeout in ms"},
				"concurrency": map[string]any{"type": "string", "enum": []string{"forbid", "allow"}, "description": "Updated concurrency policy"},
			},
			"required": []string{"node", "jobId"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": false},
	},
	{
		Name:        "gt_cron_delete",
		Description: "Delete a cron job jobId on node.",
		ReadOnly:    false,
		Destructive: true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":  map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"jobId": map[string]any{"type": "string", "description": "Cron job ID to remove"},
			},
			"required": []string{"node", "jobId"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": true},
	},
	{
		Name:        "gt_cron_run",
		Description: "Trigger immediate execution of cron job jobId on node.",
		ReadOnly:    false,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":  map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"jobId": map[string]any{"type": "string", "description": "Cron job ID to trigger"},
			},
			"required": []string{"node", "jobId"},
		},
		Annotations: map[string]any{"readOnly": false, "destructive": false},
	},
	{
		Name:        "gt_cron_logs",
		Description: "Fetch execution logs for cron job jobId on node.",
		ReadOnly:    true,
		Destructive: false,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"node":   map[string]any{"type": "string", "description": "Target node ID, name, or unique prefix"},
				"jobId":  map[string]any{"type": "string", "description": "Cron job ID"},
				"offset": map[string]any{"type": "integer", "description": "Log offset for incremental reading"},
			},
			"required": []string{"node", "jobId"},
		},
		Annotations: map[string]any{"readOnly": true, "destructive": false},
	},
}

func GetToolByName(name string) (*ToolDefinition, bool) {
	for i := range mcpTools {
		if mcpTools[i].Name == name {
			cp := mcpTools[i]
			return &cp, true
		}
	}
	return nil, false
}

func ListTools(policy *SecurityPolicy) []map[string]any {
	out := make([]map[string]any, 0, len(mcpTools))
	for _, t := range mcpTools {
		if policy != nil && policy.ReadOnly && !t.ReadOnly {
			continue
		}
		entry := map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": t.InputSchema,
		}
		if t.Annotations != nil {
			entry["annotations"] = t.Annotations
		}
		out = append(out, entry)
	}
	return out
}
