package terminal

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

const (
	maxCronExecutions    = 100
	maxCronCacheEntries  = 1024
)

var (
	validNodeIDRe = regexp.MustCompile(`^[a-zA-Z0-9_\-\.]+$`)

	cronSchedCacheMu sync.RWMutex
	cronSchedCache   = make(map[string]cron.Schedule)

	cronTZCacheMu sync.RWMutex
	cronTZCache   = make(map[string]*time.Location)
)

func getCachedCronSchedule(expr string) (cron.Schedule, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, fmt.Errorf("empty cron expression")
	}
	cronSchedCacheMu.RLock()
	sched, ok := cronSchedCache[trimmed]
	cronSchedCacheMu.RUnlock()
	if ok {
		return sched, nil
	}
	sched, err := cron.ParseStandard(trimmed)
	if err != nil {
		return nil, err
	}
	cronSchedCacheMu.Lock()
	if len(cronSchedCache) >= maxCronCacheEntries {
		cronSchedCache = make(map[string]cron.Schedule)
	}
	cronSchedCache[trimmed] = sched
	cronSchedCacheMu.Unlock()
	return sched, nil
}

func getCachedLocation(tz string) (*time.Location, error) {
	trimmed := strings.TrimSpace(tz)
	if trimmed == "" {
		return nil, fmt.Errorf("empty timezone")
	}
	cronTZCacheMu.RLock()
	loc, ok := cronTZCache[trimmed]
	cronTZCacheMu.RUnlock()
	if ok {
		return loc, nil
	}
	loc, err := time.LoadLocation(trimmed)
	if err != nil {
		return nil, err
	}
	cronTZCacheMu.Lock()
	if len(cronTZCache) >= maxCronCacheEntries {
		cronTZCache = make(map[string]*time.Location)
	}
	cronTZCache[trimmed] = loc
	cronTZCacheMu.Unlock()
	return loc, nil
}

type CronJobConfig struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Cron        string            `json:"cron"`
	Timezone    string            `json:"timezone,omitempty"`
	Source      string            `json:"source"`
	Command     string            `json:"command,omitempty"`
	ScriptName  string            `json:"scriptName,omitempty"`
	ScriptArgs  []string          `json:"scriptArgs,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	TimeoutMs   *int              `json:"timeoutMs,omitempty"`
	Concurrency string            `json:"concurrency"`
	Status      string            `json:"status"`
	CreatedAt   int64             `json:"createdAt"`
	UpdatedAt   int64             `json:"updatedAt"`
}

type CronExecutionRecord struct {
	ExecutionID string `json:"executionId"`
	JobID       string `json:"jobId"`
	JobName     string `json:"jobName"`
	TriggerTime int64  `json:"triggerTime"`
	StartTime   int64  `json:"startTime"`
	EndTime     *int64 `json:"endTime"`
	Status      string `json:"status"`
	ExitCode    *int   `json:"exitCode"`
	Error       string `json:"error,omitempty"`
	DurationMs  int64  `json:"durationMs,omitempty"`
}

type CronJobSummary struct {
	CronJobConfig
	NextRunTime   *int64               `json:"nextRunTime"`
	LastExecution *CronExecutionRecord `json:"lastExecution"`
}

type NodeCronData struct {
	NodeID     string                `json:"nodeId"`
	Timezone   string                `json:"timezone,omitempty"`
	Jobs       []CronJobConfig       `json:"jobs"`
	Executions []CronExecutionRecord `json:"executions"`
}

type CronService struct {
	mu         sync.Mutex
	storageDir string
	timezone   string
	hm         *HostManager
	cache      map[string]*NodeCronData
}

func NewCronService(storageDir, timezone string, hm *HostManager) *CronService {
	if storageDir == "" {
		home, _ := os.UserHomeDir()
		if home == "" {
			home = "."
		}
		storageDir = filepath.Join(home, ".gt", "cron")
	}
	absDir, err := filepath.Abs(storageDir)
	if err != nil {
		absDir = filepath.Clean(storageDir)
	}
	if timezone == "" {
		timezone = "Asia/Shanghai"
	}
	cs := &CronService{
		storageDir: absDir,
		timezone:   timezone,
		hm:         hm,
		cache:      make(map[string]*NodeCronData),
	}
	_ = os.MkdirAll(cs.storageDir, 0o700)
	return cs
}

func (cs *CronService) Timezone() string {
	return cs.timezone
}

func (cs *CronService) ResolveCanonicalNodeID(nodeID string) (string, error) {
	trimmed := strings.TrimSpace(nodeID)
	if trimmed == "" {
		return "", fmt.Errorf("Node ID is required")
	}
	candidate := trimmed
	if cs.hm != nil {
		if resolved := cs.hm.ResolveCanonicalHostID(trimmed); resolved != "" {
			candidate = strings.TrimSpace(resolved)
		}
	}
	if candidate == "." ||
		candidate == ".." ||
		strings.Contains(candidate, "..") ||
		strings.ContainsAny(candidate, `/\`) ||
		!validNodeIDRe.MatchString(candidate) {
		return "", fmt.Errorf("Invalid node ID: %q", nodeID)
	}
	return candidate, nil
}

func (cs *CronService) nodeFilePath(nodeID string) (string, string, error) {
	canonicalID, err := cs.ResolveCanonicalNodeID(nodeID)
	if err != nil {
		return "", "", err
	}
	filePath := filepath.Join(cs.storageDir, canonicalID+".json")
	rel, err := filepath.Rel(cs.storageDir, filePath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("Path traversal detected for node ID: %q", nodeID)
	}
	return canonicalID, filePath, nil
}

func (cs *CronService) loadNodeDataLocked(nodeID string) (*NodeCronData, error) {
	_ = os.MkdirAll(cs.storageDir, 0o700)
	canonicalID, filePath, err := cs.nodeFilePath(nodeID)
	if err != nil {
		return nil, err
	}

	if cached, ok := cs.cache[canonicalID]; ok {
		if _, statErr := os.Stat(filePath); statErr == nil {
			if cached.Timezone != cs.timezone {
				cached.Timezone = cs.timezone
				for i := range cached.Jobs {
					cached.Jobs[i].Timezone = cs.timezone
				}
				cs.saveNodeDataLocked(canonicalID, cached)
			}
			return cached, nil
		}
	}

	if raw, readErr := os.ReadFile(filePath); readErr == nil {
		var parsed NodeCronData
		if jsonErr := json.Unmarshal(raw, &parsed); jsonErr == nil {
			migrated := parsed.Timezone != cs.timezone
			if parsed.NodeID == "" {
				parsed.NodeID = canonicalID
			}
			parsed.Timezone = cs.timezone
			for i := range parsed.Jobs {
				if parsed.Jobs[i].Timezone != cs.timezone {
					migrated = true
				}
				parsed.Jobs[i].Timezone = cs.timezone
			}
			if parsed.Jobs == nil {
				parsed.Jobs = []CronJobConfig{}
			}
			if parsed.Executions == nil {
				parsed.Executions = []CronExecutionRecord{}
			}
			cs.cache[canonicalID] = &parsed
			if migrated {
				cs.saveNodeDataLocked(canonicalID, &parsed)
			}
			return &parsed, nil
		}
	}

	empty := &NodeCronData{
		NodeID:     canonicalID,
		Timezone:   cs.timezone,
		Jobs:       []CronJobConfig{},
		Executions: []CronExecutionRecord{},
	}
	cs.cache[canonicalID] = empty
	return empty, nil
}

func (cs *CronService) saveNodeDataLocked(canonicalID string, data *NodeCronData) {
	_ = os.MkdirAll(cs.storageDir, 0o700)
	filePath := filepath.Join(cs.storageDir, canonicalID+".json")
	cs.cache[canonicalID] = data

	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	tmpPath := fmt.Sprintf("%s.%d.%s.tmp", filePath, os.Getpid(), hex.EncodeToString(b[:]))
	if err := os.WriteFile(tmpPath, encoded, 0o600); err == nil {
		if renameErr := os.Rename(tmpPath, filePath); renameErr == nil {
			return
		}
		_ = os.Remove(tmpPath)
	}
	_ = os.WriteFile(filePath, encoded, 0o600)
}

func (cs *CronService) syncToAgent(canonicalID string, jobs []CronJobConfig) {
	if cs.hm == nil {
		return
	}
	_ = cs.hm.SendControlToAgent(canonicalID, map[string]any{
		"type":           "cron_sync",
		"jobs":           jobs,
		"serverTimezone": cs.timezone,
	})
}

func (cs *CronService) SyncOnConnect(nodeID string) {
	cs.mu.Lock()
	canonicalID, filePath, err := cs.nodeFilePath(nodeID)
	if err != nil {
		cs.mu.Unlock()
		return
	}
	_, statErr := os.Stat(filePath)
	if statErr == nil {
		data, loadErr := cs.loadNodeDataLocked(canonicalID)
		var jobsCopy []CronJobConfig
		if loadErr == nil {
			jobsCopy = append([]CronJobConfig(nil), data.Jobs...)
		}
		cs.mu.Unlock()
		if jobsCopy != nil {
			cs.syncToAgent(canonicalID, jobsCopy)
		}
		return
	}
	cs.saveNodeDataLocked(canonicalID, &NodeCronData{
		NodeID:     canonicalID,
		Timezone:   cs.timezone,
		Jobs:       []CronJobConfig{},
		Executions: []CronExecutionRecord{},
	})
	cs.mu.Unlock()
}

func isValidCronExpr(expr string) bool {
	_, err := getCachedCronSchedule(expr)
	return err == nil
}

func isValidTZ(tz string) bool {
	_, err := getCachedLocation(tz)
	return err == nil
}

func nextCronTime(expr, tz string) *int64 {
	sched, err := getCachedCronSchedule(expr)
	if err != nil {
		return nil
	}
	loc, err := getCachedLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	next := sched.Next(time.Now().In(loc)).UnixMilli()
	return &next
}

func (cs *CronService) GetJobs(nodeID string) ([]CronJobSummary, error) {
	cs.mu.Lock()
	data, err := cs.loadNodeDataLocked(nodeID)
	if err != nil {
		cs.mu.Unlock()
		return nil, err
	}
	jobs := append([]CronJobConfig(nil), data.Jobs...)
	execs := append([]CronExecutionRecord(nil), data.Executions...)
	cs.mu.Unlock()

	latestByJob := map[string]*CronExecutionRecord{}
	for i := range execs {
		rec := execs[i]
		if _, exists := latestByJob[rec.JobID]; !exists {
			cp := rec
			latestByJob[rec.JobID] = &cp
		}
	}

	summaries := make([]CronJobSummary, 0, len(jobs))
	for _, job := range jobs {
		job.Timezone = cs.timezone
		var nextRun *int64
		if job.Status == "active" {
			nextRun = nextCronTime(job.Cron, cs.timezone)
		}
		summaries = append(summaries, CronJobSummary{
			CronJobConfig: job,
			NextRunTime:   nextRun,
			LastExecution: latestByJob[job.ID],
		})
	}
	return summaries, nil
}

func (cs *CronService) AddJob(nodeID string, raw map[string]any) (*CronJobConfig, error) {
	cs.mu.Lock()
	canonicalID, err := cs.ResolveCanonicalNodeID(nodeID)
	if err != nil {
		cs.mu.Unlock()
		return nil, err
	}

	name, _ := raw["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		cs.mu.Unlock()
		return nil, fmt.Errorf("Cron job name is required")
	}

	cronExpr, _ := raw["cron"].(string)
	if !isValidCronExpr(cronExpr) {
		cs.mu.Unlock()
		return nil, fmt.Errorf("Invalid cron expression: %q", cronExpr)
	}
	cronExpr = strings.TrimSpace(cronExpr)

	if rawTZ, exists := raw["timezone"]; exists && rawTZ != nil {
		tzStr, _ := rawTZ.(string)
		if !isValidTZ(tzStr) {
			cs.mu.Unlock()
			return nil, fmt.Errorf("Invalid timezone: %q", tzStr)
		}
	}

	source, _ := raw["source"].(string)
	scriptName, _ := raw["scriptName"].(string)
	command, _ := raw["command"].(string)
	if source == "" {
		if strings.TrimSpace(scriptName) != "" {
			source = "hub"
		} else {
			source = "command"
		}
	}
	if source == "command" && strings.TrimSpace(command) == "" {
		cs.mu.Unlock()
		return nil, fmt.Errorf(`Command is required when source is "command"`)
	}
	if source == "hub" && strings.TrimSpace(scriptName) == "" {
		cs.mu.Unlock()
		return nil, fmt.Errorf(`scriptName is required when source is "hub"`)
	}

	data, err := cs.loadNodeDataLocked(canonicalID)
	if err != nil {
		cs.mu.Unlock()
		return nil, err
	}

	reqID, _ := raw["id"].(string)
	reqID = strings.TrimSpace(reqID)
	for _, j := range data.Jobs {
		if j.Name == name || (reqID != "" && j.ID == reqID) {
			cs.mu.Unlock()
			return nil, fmt.Errorf("Job %q already exists on node %q", j.Name, canonicalID)
		}
	}

	if reqID == "" {
		var b [4]byte
		_, _ = rand.Read(b[:])
		reqID = "cron_" + hex.EncodeToString(b[:])
	}

	var scriptArgs []string
	if rawArgs, ok := raw["scriptArgs"].([]any); ok {
		for _, a := range rawArgs {
			scriptArgs = append(scriptArgs, fmt.Sprint(a))
		}
	} else if strArgs, ok := raw["scriptArgs"].([]string); ok {
		scriptArgs = append(scriptArgs, strArgs...)
	}
	if scriptArgs == nil {
		scriptArgs = []string{}
	}

	env := map[string]string{}
	if rawEnv, ok := raw["env"].(map[string]any); ok {
		for k, v := range rawEnv {
			if v != nil {
				env[k] = fmt.Sprint(v)
			}
		}
	} else if strEnv, ok := raw["env"].(map[string]string); ok {
		for k, v := range strEnv {
			env[k] = v
		}
	}

	var timeoutPtr *int
	if v, ok := numVal(raw["timeoutMs"]); ok {
		t := int(v)
		timeoutPtr = &t
	}

	concurrency := "forbid"
	if c, _ := raw["concurrency"].(string); c == "allow" {
		concurrency = "allow"
	}
	status := "active"
	if st, _ := raw["status"].(string); st == "paused" {
		status = "paused"
	}

	cwd, _ := raw["cwd"].(string)
	now := time.Now().UnixMilli()
	newJob := CronJobConfig{
		ID:          reqID,
		Name:        name,
		Cron:        cronExpr,
		Timezone:    cs.timezone,
		Source:      source,
		Command:     strings.TrimSpace(command),
		ScriptName:  strings.TrimSpace(scriptName),
		ScriptArgs:  scriptArgs,
		Cwd:         strings.TrimSpace(cwd),
		Env:         env,
		TimeoutMs:   timeoutPtr,
		Concurrency: concurrency,
		Status:      status,
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	data.Jobs = append(data.Jobs, newJob)
	cs.saveNodeDataLocked(canonicalID, data)
	jobsCopy := append([]CronJobConfig(nil), data.Jobs...)
	cs.mu.Unlock()

	cs.syncToAgent(canonicalID, jobsCopy)
	return &newJob, nil
}

func (cs *CronService) DeleteJob(nodeID, jobID string) (bool, error) {
	cs.mu.Lock()
	canonicalID, err := cs.ResolveCanonicalNodeID(nodeID)
	if err != nil {
		cs.mu.Unlock()
		return false, err
	}
	data, err := cs.loadNodeDataLocked(canonicalID)
	if err != nil {
		cs.mu.Unlock()
		return false, err
	}
	idx := -1
	for i, j := range data.Jobs {
		if j.ID == jobID || j.Name == jobID {
			idx = i
			break
		}
	}
	if idx == -1 {
		cs.mu.Unlock()
		return false, nil
	}
	data.Jobs = append(data.Jobs[:idx], data.Jobs[idx+1:]...)
	cs.saveNodeDataLocked(canonicalID, data)
	jobsCopy := append([]CronJobConfig(nil), data.Jobs...)
	cs.mu.Unlock()

	cs.syncToAgent(canonicalID, jobsCopy)
	return true, nil
}

func (cs *CronService) UpdateJob(nodeID, jobID string, updates map[string]any) (*CronJobConfig, error) {
	cs.mu.Lock()
	canonicalID, err := cs.ResolveCanonicalNodeID(nodeID)
	if err != nil {
		cs.mu.Unlock()
		return nil, err
	}
	data, err := cs.loadNodeDataLocked(canonicalID)
	if err != nil {
		cs.mu.Unlock()
		return nil, err
	}
	idx := -1
	for i, j := range data.Jobs {
		if j.ID == jobID || j.Name == jobID {
			idx = i
			break
		}
	}
	if idx == -1 {
		cs.mu.Unlock()
		return nil, fmt.Errorf("Job %q not found on node %q", jobID, canonicalID)
	}
	job := &data.Jobs[idx]

	if rawName, exists := updates["name"]; exists && rawName != nil {
		newName := strings.TrimSpace(fmt.Sprint(rawName))
		if newName != "" && newName != job.Name {
			for _, other := range data.Jobs {
				if other.ID != job.ID && other.Name == newName {
					cs.mu.Unlock()
					return nil, fmt.Errorf("Another job with name %q already exists on node %q", newName, canonicalID)
				}
			}
			job.Name = newName
		}
	}
	if rawCron, exists := updates["cron"]; exists && rawCron != nil {
		c := fmt.Sprint(rawCron)
		if !isValidCronExpr(c) {
			cs.mu.Unlock()
			return nil, fmt.Errorf("Invalid cron expression: %q", c)
		}
		job.Cron = strings.TrimSpace(c)
	}
	if rawTZ, exists := updates["timezone"]; exists && rawTZ != nil {
		if !isValidTZ(fmt.Sprint(rawTZ)) {
			cs.mu.Unlock()
			return nil, fmt.Errorf("Invalid timezone: %q", fmt.Sprint(rawTZ))
		}
	}
	job.Timezone = cs.timezone

	if rawSrc, exists := updates["source"]; exists && rawSrc != nil {
		job.Source = fmt.Sprint(rawSrc)
	}
	if rawCmd, exists := updates["command"]; exists && rawCmd != nil {
		job.Command = strings.TrimSpace(fmt.Sprint(rawCmd))
	}
	if rawScript, exists := updates["scriptName"]; exists && rawScript != nil {
		job.ScriptName = strings.TrimSpace(fmt.Sprint(rawScript))
	}
	if rawArgs, exists := updates["scriptArgs"]; exists {
		var args []string
		if arr, ok := rawArgs.([]any); ok {
			for _, a := range arr {
				args = append(args, fmt.Sprint(a))
			}
		}
		if args == nil {
			args = []string{}
		}
		job.ScriptArgs = args
	}
	if rawCwd, exists := updates["cwd"]; exists && rawCwd != nil {
		job.Cwd = strings.TrimSpace(fmt.Sprint(rawCwd))
	}
	if rawEnv, exists := updates["env"]; exists {
		if m, ok := rawEnv.(map[string]any); ok {
			env := map[string]string{}
			for k, v := range m {
				if v != nil {
					env[k] = fmt.Sprint(v)
				}
			}
			job.Env = env
		}
	}
	if rawTO, exists := updates["timeoutMs"]; exists {
		if v, ok := numVal(rawTO); ok {
			t := int(v)
			job.TimeoutMs = &t
		}
	}
	if rawConc, exists := updates["concurrency"]; exists && rawConc != nil {
		if fmt.Sprint(rawConc) == "allow" {
			job.Concurrency = "allow"
		} else {
			job.Concurrency = "forbid"
		}
	}
	if rawStatus, exists := updates["status"]; exists && rawStatus != nil {
		job.Status = fmt.Sprint(rawStatus)
	}
	job.UpdatedAt = time.Now().UnixMilli()
	outJob := *job

	cs.saveNodeDataLocked(canonicalID, data)
	jobsCopy := append([]CronJobConfig(nil), data.Jobs...)
	cs.mu.Unlock()

	cs.syncToAgent(canonicalID, jobsCopy)
	return &outJob, nil
}

func (cs *CronService) TriggerJob(nodeID, jobID string) error {
	cs.mu.Lock()
	canonicalID, err := cs.ResolveCanonicalNodeID(nodeID)
	if err != nil {
		cs.mu.Unlock()
		return err
	}
	data, err := cs.loadNodeDataLocked(canonicalID)
	if err != nil {
		cs.mu.Unlock()
		return err
	}
	var targetJob *CronJobConfig
	for i := range data.Jobs {
		if data.Jobs[i].ID == jobID || data.Jobs[i].Name == jobID {
			cp := data.Jobs[i]
			targetJob = &cp
			break
		}
	}
	cs.mu.Unlock()

	if targetJob == nil {
		return fmt.Errorf("Job %q not found on node %q", jobID, canonicalID)
	}
	if cs.hm == nil || !cs.hm.IsAgentOnline(canonicalID) {
		return fmt.Errorf("Node %q is offline or unavailable", nodeID)
	}
	return cs.hm.SendControlToAgent(canonicalID, map[string]any{
		"type":  "cron_trigger",
		"jobId": targetJob.ID,
	})
}

func (cs *CronService) RecordExecution(nodeID string, record CronExecutionRecord) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	canonicalID, err := cs.ResolveCanonicalNodeID(nodeID)
	if err != nil {
		return err
	}
	data, err := cs.loadNodeDataLocked(canonicalID)
	if err != nil {
		return err
	}
	data.Executions = append([]CronExecutionRecord{record}, data.Executions...)
	if len(data.Executions) > maxCronExecutions {
		data.Executions = data.Executions[:maxCronExecutions]
	}
	cs.saveNodeDataLocked(canonicalID, data)
	return nil
}

func (cs *CronService) GetJobLogs(nodeID, jobID string, offset int) (map[string]any, error) {
	cs.mu.Lock()
	canonicalID, err := cs.ResolveCanonicalNodeID(nodeID)
	if err != nil {
		cs.mu.Unlock()
		return nil, err
	}
	data, err := cs.loadNodeDataLocked(canonicalID)
	if err != nil {
		cs.mu.Unlock()
		return nil, err
	}
	var targetJob *CronJobConfig
	for i := range data.Jobs {
		if data.Jobs[i].ID == jobID || data.Jobs[i].Name == jobID {
			cp := data.Jobs[i]
			targetJob = &cp
			break
		}
	}
	if targetJob == nil {
		cs.mu.Unlock()
		return nil, fmt.Errorf("Job %q not found on node %q", jobID, canonicalID)
	}
	var latestExec *CronExecutionRecord
	for i := range data.Executions {
		if data.Executions[i].JobID == targetJob.ID {
			cp := data.Executions[i]
			latestExec = &cp
			break
		}
	}
	cs.mu.Unlock()

	if latestExec == nil {
		return map[string]any{
			"success": true,
			"taskId":  nil,
			"stdout":  "",
			"stderr":  "",
			"output":  "",
			"offset":  0,
			"status":  "not_run",
			"message": "No execution records found for this job yet",
		}, nil
	}

	if cs.hm != nil {
		res := cs.hm.SendCmdRPC(nil, canonicalID, map[string]any{
			"action": "status",
			"taskId": latestExec.ExecutionID,
			"offset": offset,
		}, 30*time.Second)
		if ok, _ := res["success"].(bool); ok {
			if d, ok := res["data"].(map[string]any); ok {
				return d, nil
			}
			return res, nil
		}
	}

	return map[string]any{
		"success":    true,
		"taskId":     latestExec.ExecutionID,
		"stdout":     "",
		"stderr":     latestExec.Error,
		"output":     latestExec.Error,
		"offset":     0,
		"status":     latestExec.Status,
		"exitCode":   latestExec.ExitCode,
		"durationMs": latestExec.DurationMs,
	}, nil
}
