package mcp

import (
	"context"
	"encoding/json"
)

type SecurityPolicy struct {
	ReadOnly       bool     `json:"readOnly,omitempty"`
	AllowedNodes   []string `json:"allowedNodes,omitempty"`
	MaxOutputChars int      `json:"maxOutputChars,omitempty"`
}

type HostEntry struct {
	ID        string         `json:"id"`
	Name      string         `json:"name,omitempty"`
	Hostname  string         `json:"hostname,omitempty"`
	IP        string         `json:"ip,omitempty"`
	Platform  string         `json:"platform,omitempty"`
	Status    string         `json:"status,omitempty"`
	Online    *bool          `json:"online,omitempty"`
	Connected *bool          `json:"connected,omitempty"`
	Extra     map[string]any `json:"-"`
}

func (h HostEntry) MarshalJSON() ([]byte, error) {
	m := map[string]any{}
	for k, v := range h.Extra {
		m[k] = v
	}
	m["id"] = h.ID
	if h.Name != "" {
		m["name"] = h.Name
	}
	if h.Hostname != "" {
		m["hostname"] = h.Hostname
	}
	if h.IP != "" {
		m["ip"] = h.IP
	}
	if h.Platform != "" {
		m["platform"] = h.Platform
	}
	if h.Status != "" {
		m["status"] = h.Status
	}
	if h.Online != nil {
		m["online"] = *h.Online
	}
	if h.Connected != nil {
		m["connected"] = *h.Connected
	}
	return json.Marshal(m)
}

func (h *HostEntry) UnmarshalJSON(data []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	type alias HostEntry
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*h = HostEntry(a)
	for _, known := range []string{"id", "name", "hostname", "ip", "platform", "status", "online", "connected"} {
		delete(raw, known)
	}
	if len(raw) > 0 {
		h.Extra = raw
	}
	return nil
}

type ExecOptions struct {
	Command   string            `json:"command"`
	Cwd       string            `json:"cwd,omitempty"`
	TimeoutMs *int              `json:"timeoutMs,omitempty"`
	WaitMs    *int              `json:"waitMs,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Stdin     string            `json:"stdin,omitempty"`
}

type BackendAdapter interface {
	// 1. Cluster Nodes
	ListNodes(ctx context.Context) ([]HostEntry, error)

	// 2. Command & Task Execution
	StartExec(ctx context.Context, hostID string, opts ExecOptions) (map[string]any, error)
	GetExecStatus(ctx context.Context, hostID, taskID string, offset *int) (map[string]any, error)
	KillExec(ctx context.Context, hostID, taskID, signal string) (map[string]any, error)
	ListExec(ctx context.Context, hostID string, limit *int) (map[string]any, error)

	// 3. Remote File Management
	ListFiles(ctx context.Context, hostID, targetPath string) (map[string]any, error)
	ReadFileContent(ctx context.Context, hostID, targetPath string) (map[string]any, error)
	SaveFileContent(ctx context.Context, hostID, targetPath, content string) (map[string]any, error)
	CreateDirectory(ctx context.Context, hostID, parentPath, dirName string) (map[string]any, error)
	DeleteItem(ctx context.Context, hostID, targetPath string) (map[string]any, error)
	RenameFile(ctx context.Context, hostID, oldPath, newPath string) (map[string]any, error)

	// 4. Distributed Cron Management
	ListCronJobs(ctx context.Context, hostID string) (map[string]any, error)
	AddCronJob(ctx context.Context, hostID string, body map[string]any) (map[string]any, error)
	UpdateCronJob(ctx context.Context, hostID, jobID string, body map[string]any) (map[string]any, error)
	DeleteCronJob(ctx context.Context, hostID, jobID string) (map[string]any, error)
	TriggerCronJob(ctx context.Context, hostID, jobID string) (map[string]any, error)
	GetCronJobLogs(ctx context.Context, hostID, jobID string, offset *int) (map[string]any, error)
}

type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	ReadOnly    bool           `json:"-"`
	Destructive bool           `json:"-"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

type JsonRpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type JsonRpcResponse struct {
	Jsonrpc string        `json:"jsonrpc"`
	ID      any           `json:"id"`
	Result  any           `json:"result,omitempty"`
	Error   *JsonRpcError `json:"error,omitempty"`
}

type ToolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type ToolCallResult struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}
