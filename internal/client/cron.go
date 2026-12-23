package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

type CronAddOpts struct {
	Node        string
	Name        string
	Expr        string
	Cmd         string
	Script      string
	Workdir     string
	Concurrency string
	Args        []string
	TimeoutMs   int
	Paused      bool
}

func IsValidCronExpression(expr string) bool {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) != 5 {
		return false
	}
	_, err := cron.ParseStandard(trimmed)
	return err == nil
}

func RunCronList(ctx context.Context, c *ClientEnv, node string, jsonOut bool, format string) error {
	streams := c.streams()
	hostID, err := resolveHostBestEffort(ctx, c, node)
	if err != nil {
		return err
	}

	endpoint := "/api/terminal/cron/" + url.PathEscape(hostID)
	res, err := c.Request(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to list cron jobs on [%s]: %v", hostID, err)}
	}
	if res.Data == nil || res.Data["success"] != true {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
	}

	rawJobs, _ := res.Data["data"].([]any)
	jobs := make([]map[string]any, 0, len(rawJobs))
	for _, item := range rawJobs {
		if m, ok := item.(map[string]any); ok {
			jobs = append(jobs, m)
		}
	}

	if jsonOut {
		enc := json.NewEncoder(streams.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(jobs)
	}
	if format != "" {
		formatted := FormatTemplate(format, jobs)
		if formatted != "" {
			fmt.Fprintln(streams.Out, formatted)
		}
		return nil
	}
	if len(jobs) == 0 {
		fmt.Fprintf(streams.Out, "No cron jobs configured on [%s].\n", hostID)
		return nil
	}

	cronColWidth := 16
	for _, j := range jobs {
		if l := len(stringField(j, "cron")); l > cronColWidth {
			cronColWidth = l
		}
	}

	fmt.Fprintln(
		streams.Out,
		padRight("ID", 16)+
			padRight("NAME", 20)+
			padRight("CRON", cronColWidth+2)+
			padRight("STATUS", 10)+
			padRight("NEXT RUN", 18)+
			padRight("LAST STATUS", 14)+
			"LAST DURATION",
	)
	fmt.Fprintln(streams.Out, strings.Repeat("-", 80+cronColWidth+2))

	now := time.Now()
	for _, j := range jobs {
		var nextRunMs int64
		if nr, ok := numInt64(j["nextRunTime"]); ok {
			nextRunMs = nr
		}
		lastStatus := "-"
		lastDuration := "-"
		if le, ok := j["lastExecution"].(map[string]any); ok {
			if s := stringField(le, "status"); s != "" {
				lastStatus = s
			}
			if dm, ok := numInt64(le["durationMs"]); ok {
				lastDuration = FormatDuration(&dm)
			}
		}
		fmt.Fprintln(
			streams.Out,
			padRight(stringField(j, "id"), 16)+
				padRight(stringField(j, "name"), 20)+
				padRight(stringField(j, "cron"), cronColWidth+2)+
				padRight(stringField(j, "status"), 10)+
				padRight(FormatFutureTime(nextRunMs, now), 18)+
				padRight(lastStatus, 14)+
				lastDuration,
		)
	}
	return nil
}

func RunCronAdd(ctx context.Context, c *ClientEnv, opts CronAddOpts) error {
	streams := c.streams()
	if strings.TrimSpace(opts.Name) == "" {
		return &ExitError{Code: 1, Msg: "Error: Job name is required (--name <name>)"}
	}
	if strings.TrimSpace(opts.Expr) == "" {
		return &ExitError{Code: 1, Msg: `Error: Cron expression is required (--cron "<expression>")`}
	}
	if !IsValidCronExpression(opts.Expr) {
		return &ExitError{Code: 1, Msg: fmt.Sprintf(`Error: Invalid cron expression: "%s". Must be standard 5-part cron.`, opts.Expr)}
	}
	if strings.TrimSpace(opts.Cmd) == "" && strings.TrimSpace(opts.Script) == "" {
		return &ExitError{Code: 1, Msg: `Error: Either --cmd "<command>" or --script "<scriptName>" must be specified.`}
	}

	hostID, err := resolveHostBestEffort(ctx, c, opts.Node)
	if err != nil {
		return err
	}

	source := "command"
	if strings.TrimSpace(opts.Script) != "" {
		source = "hub"
	}
	concurrency := "forbid"
	if opts.Concurrency == "allow" {
		concurrency = "allow"
	}
	status := "active"
	if opts.Paused {
		status = "paused"
	}
	scriptArgs := opts.Args
	if scriptArgs == nil {
		scriptArgs = []string{}
	}

	payload := map[string]any{
		"name":        strings.TrimSpace(opts.Name),
		"cron":        strings.TrimSpace(opts.Expr),
		"source":      source,
		"scriptArgs":  scriptArgs,
		"concurrency": concurrency,
		"status":      status,
	}
	if cmd := strings.TrimSpace(opts.Cmd); cmd != "" {
		payload["command"] = cmd
	}
	if sc := strings.TrimSpace(opts.Script); sc != "" {
		payload["scriptName"] = sc
	}
	if wd := strings.TrimSpace(opts.Workdir); wd != "" {
		payload["cwd"] = wd
	}
	if opts.TimeoutMs > 0 {
		payload["timeoutMs"] = opts.TimeoutMs
	}

	endpoint := "/api/terminal/cron/" + url.PathEscape(hostID)
	res, err := c.Request(ctx, http.MethodPost, endpoint, payload)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to create cron job on [%s]: %v", hostID, err)}
	}
	if res.Data == nil || res.Data["success"] != true {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
	}

	created, _ := res.Data["data"].(map[string]any)
	fmt.Fprintf(
		streams.Out,
		"✓ Cron job \"%s\" (%s) created successfully on node [%s].\n",
		stringField(created, "name"),
		stringField(created, "id"),
		hostID,
	)
	return nil
}

func RunCronDelete(ctx context.Context, c *ClientEnv, node, jobID string) error {
	streams := c.streams()
	cleanJob := strings.TrimSpace(jobID)
	if cleanJob == "" {
		return &ExitError{Code: 1, Msg: "Error: Job ID or name is required."}
	}
	hostID, err := resolveHostBestEffort(ctx, c, node)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("/api/terminal/cron/%s/%s", url.PathEscape(hostID), url.PathEscape(cleanJob))
	res, err := c.Request(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to remove cron job on [%s]: %v", hostID, err)}
	}
	if res.Data == nil || res.Data["success"] != true {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
	}
	fmt.Fprintf(streams.Out, "✓ Cron job \"%s\" removed from node [%s].\n", cleanJob, hostID)
	return nil
}

func RunCronUpdateStatus(ctx context.Context, c *ClientEnv, node, jobID, status string) error {
	streams := c.streams()
	cleanJob := strings.TrimSpace(jobID)
	if cleanJob == "" {
		return &ExitError{Code: 1, Msg: "Error: Job ID or name is required."}
	}
	hostID, err := resolveHostBestEffort(ctx, c, node)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("/api/terminal/cron/%s/%s", url.PathEscape(hostID), url.PathEscape(cleanJob))
	res, err := c.Request(ctx, http.MethodPatch, endpoint, map[string]any{"status": status})
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to update cron job on [%s]: %v", hostID, err)}
	}
	if res.Data == nil || res.Data["success"] != true {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
	}
	verb := "paused"
	if status == "active" {
		verb = "resumed"
	}
	fmt.Fprintf(streams.Out, "✓ Cron job \"%s\" %s on node [%s].\n", cleanJob, verb, hostID)
	return nil
}

func RunCronRun(ctx context.Context, c *ClientEnv, node, jobID string) error {
	streams := c.streams()
	cleanJob := strings.TrimSpace(jobID)
	if cleanJob == "" {
		return &ExitError{Code: 1, Msg: "Error: Job ID or name is required."}
	}
	hostID, err := resolveHostBestEffort(ctx, c, node)
	if err != nil {
		return err
	}

	endpoint := fmt.Sprintf("/api/terminal/cron/%s/%s/run", url.PathEscape(hostID), url.PathEscape(cleanJob))
	res, err := c.Request(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to trigger cron job on [%s]: %v", hostID, err)}
	}
	if res.Data == nil || res.Data["success"] != true {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
	}
	fmt.Fprintf(streams.Out, "✓ Triggered execution for job \"%s\" on node [%s].\n", cleanJob, hostID)
	return nil
}

func RunCronLogs(ctx context.Context, c *ClientEnv, node, jobID string, follow bool, pollInterval time.Duration) error {
	streams := c.streams()
	cleanJob := strings.TrimSpace(jobID)
	if cleanJob == "" {
		return &ExitError{Code: 1, Msg: "Error: Job ID or name is required."}
	}
	hostID, err := resolveHostBestEffort(ctx, c, node)
	if err != nil {
		return err
	}

	if pollInterval < 100*time.Millisecond {
		pollInterval = 100 * time.Millisecond
	}

	var currentOffset int64
	fetchOnce := func() (running bool, err error) {
		endpoint := fmt.Sprintf("/api/terminal/cron/%s/%s/logs?offset=%d", url.PathEscape(hostID), url.PathEscape(cleanJob), currentOffset)
		res, reqErr := c.Request(ctx, http.MethodGet, endpoint, nil)
		if reqErr != nil {
			return false, reqErr
		}
		if res.Data == nil || res.Data["success"] != true {
			return false, fmt.Errorf("%s", res.ErrorText())
		}
		payload := res.Data
		if nested, ok := res.Data["data"].(map[string]any); ok {
			payload = nested
		}
		text := stringField(payload, "output")
		if text == "" {
			text = stringField(payload, "stdout")
		}
		if text != "" {
			_, _ = io.WriteString(streams.Out, text)
		}
		if off, ok := numInt64(payload["offset"]); ok {
			currentOffset = off
		} else if off, ok := numInt64(payload["outputOffset"]); ok {
			currentOffset = off
		} else {
			currentOffset += int64(len(text))
		}
		return stringField(payload, "status") == "running", nil
	}

	running, err := fetchOnce()
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to get logs for job \"%s\" on [%s]: %v", cleanJob, hostID, err)}
	}
	if !follow || !running {
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pollInterval):
		}
		running, err = fetchOnce()
		if err != nil || !running {
			return nil
		}
	}
}
