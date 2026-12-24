package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type RestAdapter struct {
	serverURL string
	adminKey  string
	client    *http.Client
}

const maxRestResponseBytes = 16 * 1024 * 1024

func NewRestAdapter(serverURL, adminKey string, client *http.Client) *RestAdapter {
	if client == nil {
		client = &http.Client{Timeout: 90 * time.Second}
	}
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if base != "" && !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	return &RestAdapter{
		serverURL: base,
		adminKey:  adminKey,
		client:    client,
	}
}

func (a *RestAdapter) doJSON(ctx context.Context, method, endpoint string, body any) (map[string]any, error) {
	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.serverURL+endpoint, reqBody)
	if err != nil {
		return nil, err
	}
	if a.adminKey != "" {
		req.Header.Set("x-admin-key", a.adminKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxRestResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(respBytes) > maxRestResponseBytes {
		return nil, fmt.Errorf("response body exceeds %d byte limit", maxRestResponseBytes)
	}

	var out map[string]any
	if len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, &out); err != nil {
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				snippet := strings.TrimSpace(string(respBytes))
				if len(snippet) > 256 {
					snippet = snippet[:256]
				}
				return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
			}
			return nil, fmt.Errorf("invalid JSON response (HTTP %d): %w", resp.StatusCode, err)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := ""
		if out != nil {
			if e, ok := out["error"].(string); ok && e != "" {
				msg = e
			} else if m, ok := out["message"].(string); ok && m != "" {
				msg = m
			}
		}
		if msg == "" {
			msg = strings.TrimSpace(string(respBytes))
			if len(msg) > 256 {
				msg = msg[:256]
			}
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	}

	if out == nil {
		return map[string]any{}, nil
	}
	return out, nil
}

func (a *RestAdapter) ListNodes(ctx context.Context) ([]HostEntry, error) {
	res, err := a.doJSON(ctx, http.MethodGet, "/api/terminal/hosts", nil)
	if err != nil {
		return nil, err
	}
	rawHosts, _ := res["hosts"].([]any)
	hosts := make([]HostEntry, 0, len(rawHosts))
	for _, item := range rawHosts {
		b, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var h HostEntry
		if err := json.Unmarshal(b, &h); err != nil {
			continue
		}
		online := h.Status == "online"
		h.Online = &online
		hosts = append(hosts, h)
	}
	return hosts, nil
}

func (a *RestAdapter) StartExec(ctx context.Context, hostID string, opts ExecOptions) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodPost, "/api/terminal/exec/"+url.PathEscape(hostID), opts)
}

func (a *RestAdapter) GetExecStatus(ctx context.Context, hostID, taskID string, offset *int) (map[string]any, error) {
	q := ""
	if offset != nil {
		q = "?offset=" + strconv.Itoa(*offset)
	}
	return a.doJSON(ctx, http.MethodGet, "/api/terminal/exec/"+url.PathEscape(hostID)+"/"+url.PathEscape(taskID)+q, nil)
}

func (a *RestAdapter) KillExec(ctx context.Context, hostID, taskID, signal string) (map[string]any, error) {
	if signal == "" {
		signal = "SIGTERM"
	}
	return a.doJSON(ctx, http.MethodPost, "/api/terminal/exec/"+url.PathEscape(hostID)+"/"+url.PathEscape(taskID)+"/kill", map[string]any{
		"signal": signal,
	})
}

func (a *RestAdapter) ListExec(ctx context.Context, hostID string, limit *int) (map[string]any, error) {
	q := ""
	if limit != nil {
		q = "?limit=" + strconv.Itoa(*limit)
	}
	return a.doJSON(ctx, http.MethodGet, "/api/terminal/exec/"+url.PathEscape(hostID)+q, nil)
}

func (a *RestAdapter) ListFiles(ctx context.Context, hostID, targetPath string) (map[string]any, error) {
	q := ""
	if targetPath != "" {
		q = "?path=" + url.QueryEscape(targetPath)
	}
	return a.doJSON(ctx, http.MethodGet, "/api/terminal/files/"+url.PathEscape(hostID)+"/list"+q, nil)
}

func (a *RestAdapter) ReadFileContent(ctx context.Context, hostID, targetPath string) (map[string]any, error) {
	q := "?path=" + url.QueryEscape(targetPath)
	return a.doJSON(ctx, http.MethodGet, "/api/terminal/files/"+url.PathEscape(hostID)+"/content"+q, nil)
}

func (a *RestAdapter) SaveFileContent(ctx context.Context, hostID, targetPath, content string) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodPost, "/api/terminal/files/"+url.PathEscape(hostID)+"/save", map[string]any{
		"path":    targetPath,
		"content": content,
	})
}

func (a *RestAdapter) CreateDirectory(ctx context.Context, hostID, parentPath, dirName string) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodPost, "/api/terminal/files/"+url.PathEscape(hostID)+"/mkdir", map[string]any{
		"path":    parentPath,
		"dirName": dirName,
	})
}

func (a *RestAdapter) DeleteItem(ctx context.Context, hostID, targetPath string) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodDelete, "/api/terminal/files/"+url.PathEscape(hostID)+"/delete", map[string]any{
		"path": targetPath,
	})
}

func (a *RestAdapter) RenameFile(ctx context.Context, hostID, oldPath, newPath string) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodPost, "/api/terminal/files/"+url.PathEscape(hostID)+"/rename", map[string]any{
		"oldPath": oldPath,
		"newPath": newPath,
	})
}

func (a *RestAdapter) ListCronJobs(ctx context.Context, hostID string) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodGet, "/api/terminal/cron/"+url.PathEscape(hostID), nil)
}

func (a *RestAdapter) AddCronJob(ctx context.Context, hostID string, body map[string]any) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodPost, "/api/terminal/cron/"+url.PathEscape(hostID), body)
}

func (a *RestAdapter) UpdateCronJob(ctx context.Context, hostID, jobID string, body map[string]any) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodPatch, "/api/terminal/cron/"+url.PathEscape(hostID)+"/"+url.PathEscape(jobID), body)
}

func (a *RestAdapter) DeleteCronJob(ctx context.Context, hostID, jobID string) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodDelete, "/api/terminal/cron/"+url.PathEscape(hostID)+"/"+url.PathEscape(jobID), nil)
}

func (a *RestAdapter) TriggerCronJob(ctx context.Context, hostID, jobID string) (map[string]any, error) {
	return a.doJSON(ctx, http.MethodPost, "/api/terminal/cron/"+url.PathEscape(hostID)+"/"+url.PathEscape(jobID)+"/run", nil)
}

func (a *RestAdapter) GetCronJobLogs(ctx context.Context, hostID, jobID string, offset *int) (map[string]any, error) {
	q := ""
	if offset != nil {
		q = "?offset=" + strconv.Itoa(*offset)
	}
	return a.doJSON(ctx, http.MethodGet, "/api/terminal/cron/"+url.PathEscape(hostID)+"/"+url.PathEscape(jobID)+"/logs"+q, nil)
}
