package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tonyogo/gt-hub/internal/config"
)

type IOStreams struct {
	In    io.Reader
	Out   io.Writer
	Err   io.Writer
	IsTTY bool
}

type ClientEnv struct {
	Server     string
	Key        string
	Context    string
	Store      *config.Store
	HTTPClient *http.Client
	Streams    IOStreams
}

func (c *ClientEnv) streams() IOStreams {
	in := c.Streams.In
	if in == nil {
		in = os.Stdin
	}
	out := c.Streams.Out
	if out == nil {
		out = os.Stdout
	}
	errW := c.Streams.Err
	if errW == nil {
		errW = os.Stderr
	}
	return IOStreams{
		In:    in,
		Out:   out,
		Err:   errW,
		IsTTY: c.Streams.IsTTY,
	}
}

func (c *ClientEnv) store() *config.Store {
	if c.Store != nil {
		return c.Store
	}
	return config.DefaultStore()
}

func (c *ClientEnv) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

type APIResponse struct {
	Status int
	Raw    []byte
	Data   map[string]any
}

func (c *ClientEnv) Request(ctx context.Context, method, endpoint string, body any) (*APIResponse, error) {
	targetURL, err := ResolveEndpointURL(c.Server, endpoint, nil)
	if err != nil {
		return nil, err
	}

	var reqBody io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reqBody = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), targetURL, reqBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if c.Key != "" {
		req.Header.Set("x-admin-key", c.Key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	rawBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var data map[string]any
	if len(bytes.TrimSpace(rawBytes)) > 0 {
		var parsed map[string]any
		if jsonErr := json.Unmarshal(rawBytes, &parsed); jsonErr == nil {
			data = parsed
		}
	}

	return &APIResponse{
		Status: resp.StatusCode,
		Raw:    rawBytes,
		Data:   data,
	}, nil
}

func (r *APIResponse) ErrorText() string {
	if r != nil && r.Data != nil {
		if msg, ok := r.Data["error"].(string); ok && msg != "" {
			return msg
		}
	}
	if r != nil {
		return fmt.Sprintf("HTTP %d", r.Status)
	}
	return "unknown error"
}

var safeShellArgRe = regexp.MustCompile(`^[a-zA-Z0-9_.\-\/=:@]+$`)

func QuoteShellArg(arg string) string {
	if safeShellArgRe.MatchString(arg) {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

func FormatRelativeTime(tsMs int64, now time.Time) string {
	if tsMs <= 0 {
		return "Never"
	}
	diff := now.UnixMilli() - tsMs
	if diff < 10_000 {
		return "Just now"
	}
	if diff < 60_000 {
		return fmt.Sprintf("%ds ago", diff/1000)
	}
	if diff < 3_600_000 {
		return fmt.Sprintf("%dm ago", diff/60_000)
	}
	if diff < 86_400_000 {
		return fmt.Sprintf("%dh ago", diff/3_600_000)
	}
	return fmt.Sprintf("%dd ago", diff/86_400_000)
}

func FormatFutureTime(tsMs int64, now time.Time) string {
	if tsMs <= 0 {
		return "-"
	}
	diff := tsMs - now.UnixMilli()
	if diff <= 0 {
		return "Due now"
	}
	if diff < 60_000 {
		return fmt.Sprintf("in %ds", diff/1000)
	}
	if diff < 3_600_000 {
		return fmt.Sprintf("in %dm", diff/60_000)
	}
	if diff < 86_400_000 {
		return fmt.Sprintf("in %dh", diff/3_600_000)
	}
	return fmt.Sprintf("in %dd", diff/86_400_000)
}

func FormatDuration(ms *int64) string {
	if ms == nil {
		return "-"
	}
	v := *ms
	if v < 1000 {
		return fmt.Sprintf("%dms", v)
	}
	if v < 60_000 {
		return fmt.Sprintf("%.1fs", float64(v)/1000.0)
	}
	return fmt.Sprintf("%.1fm", float64(v)/60_000.0)
}

var (
	tablePrefixRe      = regexp.MustCompile(`(?i)^table\s+`)
	templateKeyRe      = regexp.MustCompile(`\{\{\s*\.([a-zA-Z0-9_]+)\s*\}\}`)
	camelCaseSplitRe   = regexp.MustCompile(`([a-z])([A-Z])`)
	windowsDrivePathRe = regexp.MustCompile(`^[a-zA-Z]:[\\/]`)
	multiSlashRe       = regexp.MustCompile(`/+`)
)

func formatAnyValue(v any) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	case bool:
		return strconv.FormatBool(val)
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	case json.Number:
		return val.String()
	default:
		return fmt.Sprint(val)
	}
}

func resolveTemplateVal(item map[string]any, key string) string {
	if item == nil {
		return ""
	}
	lowerKey := strings.ToLower(key)
	for k, v := range item {
		if strings.ToLower(k) == lowerKey {
			return formatAnyValue(v)
		}
	}
	switch lowerKey {
	case "taskid":
		if v, ok := item["id"]; ok && v != nil {
			return formatAnyValue(v)
		}
	case "id":
		if v, ok := item["taskId"]; ok && v != nil {
			return formatAnyValue(v)
		}
	case "exitcode":
		if v, ok := item["exitCode"]; ok && v != nil {
			return formatAnyValue(v)
		}
	}
	return ""
}

func FormatTemplate(tmpl string, items []map[string]any) string {
	trimmed := strings.TrimSpace(tmpl)
	if trimmed == "" {
		return ""
	}
	isTable := tablePrefixRe.MatchString(trimmed)
	rawPattern := trimmed
	if isTable {
		rawPattern = strings.TrimSpace(trimmed[5:])
	}

	type keyMatch struct {
		raw string
		key string
	}
	matches := templateKeyRe.FindAllStringSubmatch(rawPattern, -1)
	keyMatches := make([]keyMatch, 0, len(matches))
	for _, m := range matches {
		keyMatches = append(keyMatches, keyMatch{raw: m[0], key: m[1]})
	}

	if !isTable {
		lines := make([]string, 0, len(items))
		for _, item := range items {
			line := rawPattern
			for _, km := range keyMatches {
				line = strings.ReplaceAll(line, km.raw, resolveTemplateVal(item, km.key))
			}
			line = strings.ReplaceAll(line, `\t`, "\t")
			line = strings.ReplaceAll(line, `\n`, "\n")
			lines = append(lines, line)
		}
		return strings.Join(lines, "\n")
	}

	headers := make([]string, len(keyMatches))
	for i, km := range keyMatches {
		headers[i] = strings.ToUpper(camelCaseSplitRe.ReplaceAllString(km.key, "$1 $2"))
	}

	allRows := make([][]string, 0, 1+len(items))
	allRows = append(allRows, headers)
	for _, item := range items {
		row := make([]string, len(keyMatches))
		for i, km := range keyMatches {
			row[i] = resolveTemplateVal(item, km.key)
		}
		allRows = append(allRows, row)
	}

	colWidths := make([]int, len(headers))
	for colIdx := range headers {
		maxLen := 0
		for _, row := range allRows {
			if len(row[colIdx]) > maxLen {
				maxLen = len(row[colIdx])
			}
		}
		colWidths[colIdx] = maxLen
	}

	outLines := make([]string, 0, len(allRows))
	for _, row := range allRows {
		var sb strings.Builder
		for colIdx, cell := range row {
			if colIdx == len(row)-1 {
				sb.WriteString(cell)
			} else {
				sb.WriteString(padRight(cell, colWidths[colIdx]+3))
			}
		}
		outLines = append(outLines, strings.TrimRight(sb.String(), " "))
	}
	return strings.Join(outLines, "\n")
}

func padRight(s string, width int) string {
	if len(s) >= width {
		return s
	}
	return s + strings.Repeat(" ", width-len(s))
}

func IsRemoteSpec(s string) bool {
	if windowsDrivePathRe.MatchString(s) {
		return false
	}
	return strings.IndexByte(s, ':') > 0
}

func ParseRemoteSpec(s string) (host, path string) {
	idx := strings.IndexByte(s, ':')
	if idx < 0 {
		return "", s
	}
	host = strings.TrimSpace(s[:idx])
	path = strings.TrimSpace(s[idx+1:])
	if path == "" {
		path = "."
	}
	return host, path
}

func ResolveEndpointURL(serverURL, endpoint string, query map[string]string) (string, error) {
	normalized := strings.TrimSpace(serverURL)
	if !strings.HasPrefix(normalized, "http://") &&
		!strings.HasPrefix(normalized, "https://") &&
		!strings.HasPrefix(normalized, "ws://") &&
		!strings.HasPrefix(normalized, "wss://") {
		normalized = "http://" + normalized
	}
	parsed, err := url.Parse(normalized)
	if err != nil {
		return "", err
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""

	epPath := endpoint
	epQuery := ""
	if qIdx := strings.IndexByte(endpoint, '?'); qIdx >= 0 {
		epPath = endpoint[:qIdx]
		epQuery = endpoint[qIdx+1:]
	}

	basePath := strings.TrimRight(parsed.Path, "/")
	cleanEpPath := strings.TrimLeft(epPath, "/")
	joined := multiSlashRe.ReplaceAllString(basePath+"/"+cleanEpPath, "/")
	if !strings.HasPrefix(joined, "/") {
		joined = "/" + joined
	}
	parsed.Path = joined

	params := url.Values{}
	if epQuery != "" {
		if epVals, err := url.ParseQuery(epQuery); err == nil {
			for k, vals := range epVals {
				if len(vals) > 0 {
					params.Set(k, vals[len(vals)-1])
				}
			}
		}
	}
	for k, v := range query {
		if v != "" {
			params.Set(k, v)
		}
	}
	parsed.RawQuery = params.Encode()
	return parsed.String(), nil
}

func ResolveWsEndpointURL(serverURL, endpoint string, query map[string]string) (string, error) {
	safeQuery := make(map[string]string, len(query))
	for k, v := range query {
		lower := strings.ToLower(k)
		if lower == "key" || lower == "x-admin-key" || lower == "admin_key" || lower == "ticket" || lower == "timezone" || v == "" {
			continue
		}
		safeQuery[k] = v
	}

	resolvedStr, err := ResolveEndpointURL(serverURL, endpoint, safeQuery)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(resolvedStr)
	if err != nil {
		return "", err
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			lower := strings.ToLower(k)
			if lower == "key" || lower == "x-admin-key" || lower == "admin_key" || lower == "ticket" || lower == "timezone" {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
	}

	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		u.Scheme = "ws"
	}
	return u.String(), nil
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func ResolveHost(ctx context.Context, c *ClientEnv, input string) (id, name string, err error) {
	cleanInput := strings.TrimSpace(input)
	if cleanInput == "" {
		return "", "", errors.New("Host identifier is required")
	}

	res, err := c.Request(ctx, http.MethodGet, "/api/terminal/hosts", nil)
	if err != nil {
		return "", "", err
	}
	if res.Data == nil {
		return "", "", fmt.Errorf("Failed to query hosts from server: %s", res.ErrorText())
	}
	rawHosts, ok := res.Data["hosts"].([]any)
	if !ok {
		return "", "", fmt.Errorf("Failed to query hosts from server: %s", res.ErrorText())
	}

	hosts := make([]map[string]any, 0, len(rawHosts))
	for _, item := range rawHosts {
		if m, ok := item.(map[string]any); ok {
			hosts = append(hosts, m)
		}
	}

	hostLabel := func(h map[string]any) string {
		if n := stringField(h, "name"); n != "" {
			return n
		}
		return stringField(h, "id")
	}

	// 1. Exact ID match
	for _, h := range hosts {
		if stringField(h, "id") == cleanInput {
			return stringField(h, "id"), hostLabel(h), nil
		}
	}

	// 2. Exact name match (case-sensitive first, then case-insensitive)
	var namePool []map[string]any
	for _, h := range hosts {
		if stringField(h, "name") == cleanInput {
			namePool = append(namePool, h)
		}
	}
	if len(namePool) == 0 {
		for _, h := range hosts {
			if n := stringField(h, "name"); n != "" && strings.EqualFold(n, cleanInput) {
				namePool = append(namePool, h)
			}
		}
	}
	if len(namePool) > 0 {
		var onlineMatches []map[string]any
		for _, h := range namePool {
			if stringField(h, "status") == "online" {
				onlineMatches = append(onlineMatches, h)
			}
		}
		if len(onlineMatches) > 1 {
			var lines []string
			for _, m := range onlineMatches {
				dn := stringField(m, "name")
				if dn == "" {
					dn = "unnamed"
				}
				lines = append(lines, fmt.Sprintf("  - %s (%s)", stringField(m, "id"), dn))
			}
			return "", "", fmt.Errorf("Ambiguous host identifier '%s': matches multiple online hosts:\n%s", cleanInput, strings.Join(lines, "\n"))
		}
		picked := namePool[0]
		if len(onlineMatches) > 0 {
			picked = onlineMatches[0]
		}
		return stringField(picked, "id"), hostLabel(picked), nil
	}

	// 3. Prefix match on id or name
	lowerInput := strings.ToLower(cleanInput)
	var matches []map[string]any
	for _, h := range hosts {
		hid := strings.ToLower(stringField(h, "id"))
		hname := strings.ToLower(stringField(h, "name"))
		if (hid != "" && strings.HasPrefix(hid, lowerInput)) || (hname != "" && strings.HasPrefix(hname, lowerInput)) {
			matches = append(matches, h)
		}
	}

	if len(matches) == 1 {
		return stringField(matches[0], "id"), hostLabel(matches[0]), nil
	}
	if len(matches) > 1 {
		var onlineMatches []map[string]any
		for _, h := range matches {
			if stringField(h, "status") == "online" {
				onlineMatches = append(onlineMatches, h)
			}
		}
		if len(onlineMatches) == 1 {
			return stringField(onlineMatches[0], "id"), hostLabel(onlineMatches[0]), nil
		}
		var lines []string
		for _, m := range matches {
			dn := stringField(m, "name")
			if dn == "" {
				dn = "unnamed"
			}
			lines = append(lines, fmt.Sprintf("  - %s (%s)", stringField(m, "id"), dn))
		}
		return "", "", fmt.Errorf("Ambiguous host identifier '%s': matches multiple hosts:\n%s", cleanInput, strings.Join(lines, "\n"))
	}

	return "", "", fmt.Errorf("No such host: '%s'", cleanInput)
}

func ResolveTaskID(tasks []map[string]any, input string) (string, error) {
	cleanInput := strings.TrimSpace(input)
	if cleanInput == "" {
		return "", errors.New("Task identifier is required")
	}

	for _, t := range tasks {
		if stringField(t, "taskId") == cleanInput {
			return cleanInput, nil
		}
	}

	var matches []map[string]any
	for _, t := range tasks {
		tid := stringField(t, "taskId")
		if strings.HasPrefix(tid, cleanInput) || strings.Contains(tid, cleanInput) {
			matches = append(matches, t)
		}
	}
	if len(matches) == 1 {
		return stringField(matches[0], "taskId"), nil
	}
	if len(matches) > 1 {
		var lines []string
		for _, m := range matches {
			lines = append(lines, fmt.Sprintf("  - %s", stringField(m, "taskId")))
		}
		return "", fmt.Errorf("Ambiguous task identifier '%s': matches multiple tasks:\n%s", cleanInput, strings.Join(lines, "\n"))
	}

	return "", fmt.Errorf("No such task: '%s'", cleanInput)
}
