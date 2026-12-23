package client

import (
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

func resolveHostBestEffort(ctx context.Context, c *ClientEnv, node string) (string, error) {
	id, _, err := ResolveHost(ctx, c, node)
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "Ambiguous") || strings.Contains(msg, "No such host") {
			return "", &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", msg)}
		}
		return node, nil
	}
	return id, nil
}

func RunTaskList(ctx context.Context, c *ClientEnv, node string, jsonOut bool, format string) error {
	streams := c.streams()
	hostID, err := resolveHostBestEffort(ctx, c, node)
	if err != nil {
		return err
	}

	endpoint := "/api/terminal/exec/" + url.PathEscape(hostID)
	res, err := c.Request(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to list tasks on [%s]: %v", hostID, err)}
	}

	if jsonOut {
		enc := json.NewEncoder(streams.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(res.Data)
	}

	if res.Data == nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
	}
	if okFlag, _ := res.Data["success"].(bool); !okFlag {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
	}
	rawTasks, _ := res.Data["tasks"].([]any)
	tasks := make([]map[string]any, 0, len(rawTasks))
	for _, item := range rawTasks {
		if m, ok := item.(map[string]any); ok {
			tasks = append(tasks, m)
		}
	}

	if format != "" {
		formatted := FormatTemplate(format, tasks)
		if formatted != "" {
			fmt.Fprintln(streams.Out, formatted)
		}
		return nil
	}

	if len(tasks) == 0 {
		fmt.Fprintf(streams.Out, "No recent tasks recorded on [%s].\n", hostID)
		return nil
	}

	fmt.Fprintln(streams.Out, padRight("TASK ID", 26)+padRight("STATUS", 12)+padRight("EXIT", 8)+padRight("START TIME", 14)+"COMMAND")
	fmt.Fprintln(streams.Out, strings.Repeat("-", 80))

	for _, t := range tasks {
		startMs, _ := numInt64(t["startTime"])
		timeStr := time.UnixMilli(startMs).Local().Format("15:04:05")
		exitStr := "-"
		if ec, ok := numInt64(t["exitCode"]); ok {
			exitStr = strconv.FormatInt(ec, 10)
		}
		fmt.Fprintln(
			streams.Out,
			padRight(stringField(t, "taskId"), 26)+
				padRight(stringField(t, "status"), 12)+
				padRight(exitStr, 8)+
				padRight(timeStr, 14)+
				stringField(t, "command"),
		)
	}
	return nil
}

func resolveHostTaskID(ctx context.Context, c *ClientEnv, hostID, taskInput string) (string, error) {
	listRes, err := c.Request(ctx, http.MethodGet, "/api/terminal/exec/"+url.PathEscape(hostID), nil)
	if err == nil && listRes.Data != nil {
		if okFlag, _ := listRes.Data["success"].(bool); okFlag {
			rawTasks, _ := listRes.Data["tasks"].([]any)
			tasks := make([]map[string]any, 0, len(rawTasks))
			for _, item := range rawTasks {
				if m, ok := item.(map[string]any); ok {
					tasks = append(tasks, m)
				}
			}
			if taskInput == "" {
				if len(tasks) == 0 {
					return "", &ExitError{Code: 1, Msg: fmt.Sprintf("No tasks found on node [%s].", hostID)}
				}
				return stringField(tasks[0], "taskId"), nil
			}
			resolved, rErr := ResolveTaskID(tasks, taskInput)
			if rErr != nil {
				return "", &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", rErr.Error())}
			}
			return resolved, nil
		}
	}
	if taskInput == "" {
		return "", &ExitError{Code: 1, Msg: fmt.Sprintf("Error: No taskId specified and could not deduce latest task on node [%s].", hostID)}
	}
	return taskInput, nil
}

func RunTaskLogs(ctx context.Context, c *ClientEnv, node, taskID string, follow bool, pollInterval time.Duration, jsonOut bool) error {
	streams := c.streams()
	hostID, err := resolveHostBestEffort(ctx, c, node)
	if err != nil {
		return err
	}

	resolvedTaskID, err := resolveHostTaskID(ctx, c, hostID, taskID)
	if err != nil {
		return err
	}

	if !follow {
		endpoint := fmt.Sprintf("/api/terminal/exec/%s/%s", url.PathEscape(hostID), url.PathEscape(resolvedTaskID))
		res, err := c.Request(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to get logs for [%s]: %v", resolvedTaskID, err)}
		}
		if jsonOut {
			enc := json.NewEncoder(streams.Out)
			enc.SetIndent("", "  ")
			return enc.Encode(res.Data)
		}
		if res.Data == nil || res.Data["success"] != true {
			return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
		}

		d := res.Data
		exitStr := "N/A"
		if ec, ok := numInt64(d["exitCode"]); ok {
			exitStr = strconv.FormatInt(ec, 10)
		}
		fmt.Fprintf(streams.Out, "Task:     %s\n", stringField(d, "taskId"))
		fmt.Fprintf(streams.Out, "Host:     %s\n", stringField(d, "hostId"))
		fmt.Fprintf(streams.Out, "Status:   %s\n", stringField(d, "status"))
		fmt.Fprintf(streams.Out, "ExitCode: %s\n", exitStr)

		outputText := stringField(d, "output")
		if outputText == "" {
			outputText = stringField(d, "stdout")
		}
		if outputText != "" {
			fmt.Fprintln(streams.Out, "\n--- Output ---")
			_, _ = io.WriteString(streams.Out, outputText)
			if !strings.HasSuffix(outputText, "\n") {
				fmt.Fprintln(streams.Out)
			}
		}
		return nil
	}

	if pollInterval <= 0 {
		pollInterval = 500 * time.Millisecond
	}

	var offset int64
	consecutiveErrors := 0
	const maxConsecutiveErrors = 30

	for {
		endpoint := fmt.Sprintf("/api/terminal/exec/%s/%s?offset=%d", url.PathEscape(hostID), url.PathEscape(resolvedTaskID), offset)
		res, err := c.Request(ctx, http.MethodGet, endpoint, nil)
		if err == nil && res.Data != nil && res.Data["success"] == true {
			if consecutiveErrors >= 3 {
				fmt.Fprintf(streams.Err, "\n[%s] Connection restored, continuing stream...\n", hostID)
			}
			consecutiveErrors = 0
			d := res.Data
			stdoutStr := stringField(d, "stdout")
			stderrStr := stringField(d, "stderr")
			if stdoutStr != "" {
				_, _ = io.WriteString(streams.Out, stdoutStr)
			}
			if stderrStr != "" {
				_, _ = io.WriteString(streams.Err, stderrStr)
			}
			if stdoutStr == "" && stderrStr == "" {
				if outStr := stringField(d, "output"); outStr != "" {
					_, _ = io.WriteString(streams.Out, outStr)
				}
			}
			if nextOff, ok := numInt64(d["outputOffset"]); ok {
				offset = nextOff
			} else if nextOff, ok := numInt64(d["offset"]); ok {
				offset = nextOff
			}

			status := stringField(d, "status")
			if status != "running" {
				exitCode := 0
				if ec, ok := numInt64(d["exitCode"]); ok {
					exitCode = int(ec)
				} else if status != "completed" {
					exitCode = 1
				}
				if exitCode != 0 {
					return &ExitError{Code: exitCode}
				}
				return nil
			}
		} else {
			consecutiveErrors++
			if consecutiveErrors >= maxConsecutiveErrors {
				return &ExitError{Code: 1, Msg: fmt.Sprintf("\n<<< [%s] Connection lost after %d retries while streaming task [%s]. Aborting.", hostID, maxConsecutiveErrors, resolvedTaskID)}
			}
			if consecutiveErrors == 3 {
				fmt.Fprintf(streams.Err, "\n[%s] Server temporarily unavailable, waiting for reconnection...\n", hostID)
			}
		}

		select {
		case <-ctx.Done():
			return &ExitError{Code: 130}
		case <-time.After(pollInterval):
		}
	}
}

func RunTaskKill(ctx context.Context, c *ClientEnv, node, taskID, signal string, jsonOut bool) error {
	streams := c.streams()
	if signal == "" {
		signal = "SIGTERM"
	}
	hostID, err := resolveHostBestEffort(ctx, c, node)
	if err != nil {
		return err
	}
	resolvedTaskID, err := resolveHostTaskID(ctx, c, hostID, taskID)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("/api/terminal/exec/%s/%s/kill", url.PathEscape(hostID), url.PathEscape(resolvedTaskID))
	res, err := c.Request(ctx, http.MethodPost, endpoint, map[string]any{"signal": signal})
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to kill task [%s]: %v", resolvedTaskID, err)}
	}
	if jsonOut {
		enc := json.NewEncoder(streams.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(res.Data)
	}
	if res.Data != nil && res.Data["success"] == true {
		fmt.Fprintf(streams.Out, "Kill signal sent to task [%s] on host [%s].\n", resolvedTaskID, hostID)
		return nil
	}
	return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
}
