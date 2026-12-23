package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func RunNodes(ctx context.Context, c *ClientEnv, showAll, jsonOut bool, format string) error {
	streams := c.streams()
	res, err := c.Request(ctx, http.MethodGet, "/api/terminal/hosts", nil)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to query hosts: %v", err)}
	}
	if res.Data == nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
	}
	rawHosts, ok := res.Data["hosts"].([]any)
	if !ok {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Error: %s", res.ErrorText())}
	}

	localMachineID, _ := c.store().GetMachineID()

	hosts := make([]map[string]any, 0, len(rawHosts))
	for _, item := range rawHosts {
		if m, ok := item.(map[string]any); ok {
			hosts = append(hosts, m)
		}
	}

	isLocalHost := func(h map[string]any) bool {
		if localMachineID == "" {
			return false
		}
		return stringField(h, "machineId") == localMachineID || stringField(h, "id") == localMachineID
	}

	if jsonOut {
		enc := json.NewEncoder(streams.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(res.Data)
	}

	filtered := make([]map[string]any, 0, len(hosts))
	for _, h := range hosts {
		if showAll || stringField(h, "status") == "online" {
			filtered = append(filtered, h)
		}
	}

	if format != "" {
		formatted := FormatTemplate(format, filtered)
		if formatted != "" {
			fmt.Fprintln(streams.Out, formatted)
		}
		return nil
	}

	if len(filtered) == 0 {
		if showAll {
			fmt.Fprintln(streams.Out, "No terminal agent hosts recorded.")
		} else {
			fmt.Fprintln(streams.Out, "No online terminal agent hosts found. (Use -a to show offline)")
		}
		return nil
	}

	headers := []string{"NODE ID", "NAME", "STATUS", "VERSION", "PLATFORM", "IP", "LAST SEEN"}
	minWidths := []int{18, 20, 10, 10, 10, 16, 10}
	now := time.Now()

	rows := make([][]string, 0, len(filtered))
	for _, h := range filtered {
		baseName := stringField(h, "name")
		if baseName == "" {
			baseName = stringField(h, "hostname")
		}
		nameStr := baseName
		if isLocalHost(h) && !strings.HasSuffix(baseName, "(local)") {
			nameStr = baseName + " (local)"
		}
		statusStr := "offline"
		if stringField(h, "status") == "online" {
			statusStr = "online"
		}
		verStr := stringField(h, "version")
		if verStr == "" {
			verStr = "-"
		}
		var displayTime int64
		if statusStr == "online" {
			if st, ok := numInt64(h["startTime"]); ok {
				displayTime = st
			}
		}
		if displayTime == 0 {
			if ls, ok := numInt64(h["lastSeen"]); ok {
				displayTime = ls
			}
		}
		rows = append(rows, []string{
			stringField(h, "id"),
			nameStr,
			statusStr,
			verStr,
			stringField(h, "platform"),
			stringField(h, "ip"),
			FormatRelativeTime(displayTime, now),
		})
	}

	colWidths := make([]int, len(headers))
	for i, header := range headers {
		w := len(header)
		if minWidths[i] > w {
			w = minWidths[i]
		}
		for _, r := range rows {
			if len(r[i]) > w {
				w = len(r[i])
			}
		}
		colWidths[i] = w
	}

	var headerLine strings.Builder
	for i, h := range headers {
		if i == len(headers)-1 {
			headerLine.WriteString(h)
		} else {
			headerLine.WriteString(padRight(h, colWidths[i]+3))
		}
	}
	hStr := headerLine.String()
	fmt.Fprintln(streams.Out, hStr)
	fmt.Fprintln(streams.Out, strings.Repeat("-", len(hStr)))

	for _, row := range rows {
		var line strings.Builder
		for i, cell := range row {
			if i == len(row)-1 {
				line.WriteString(cell)
			} else {
				line.WriteString(padRight(cell, colWidths[i]+3))
			}
		}
		fmt.Fprintln(streams.Out, line.String())
	}

	return nil
}

func RunNodesPrune(ctx context.Context, c *ClientEnv, jsonOut bool) error {
	streams := c.streams()
	res, err := c.Request(ctx, http.MethodDelete, "/api/terminal/hosts/offline", nil)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to prune offline hosts: %v", err)}
	}
	if jsonOut {
		enc := json.NewEncoder(streams.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(res.Data)
	}
	if res.Status == http.StatusOK && res.Data != nil {
		if okFlag, _ := res.Data["success"].(bool); okFlag {
			var count int64
			if v, ok := numInt64(res.Data["prunedCount"]); ok {
				count = v
			} else if v, ok := numInt64(res.Data["removed"]); ok {
				count = v
			}
			fmt.Fprintf(streams.Out, "Pruned %d offline host(s).\n", count)
			return nil
		}
	}
	return &ExitError{Code: 1, Msg: fmt.Sprintf("Failed to prune offline hosts: %s", res.ErrorText())}
}

func numInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}
