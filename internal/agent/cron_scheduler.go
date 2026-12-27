package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/Tonyogo/gt-hub/internal/client"
)

const (
	defaultCronTimezone = "Asia/Shanghai"
	maxCronHistory      = 100
)

var (
	cronExecSeq       atomic.Uint64
	validScriptNameRe = regexp.MustCompile(`^[a-zA-Z0-9_.\-]+$`)
)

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
	TimeoutMs   int               `json:"timeoutMs,omitempty"`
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
	LastExecution *CronExecutionRecord `json:"lastExecution,omitempty"`
}

type CronSchedulerOptions struct {
	StorageFile      string
	HistoryFile      string
	CacheDir         string
	ServerTimezone   string
	TaskManager      *TaskManager
	GetScriptContent func(name string) (string, error)
}

type CronScheduler struct {
	mu                       sync.Mutex
	ioMu                     sync.Mutex
	storageFile              string
	historyFile              string
	cacheDir                 string
	taskManager              *TaskManager
	getScriptContent         func(name string) (string, error)
	ServerTimezone           string
	jobs                     map[string]CronJobConfig
	jobOrder                 []string
	activeTimers             map[string]*time.Timer
	history                  []CronExecutionRecord
	lastScheduledTriggerTime map[string]int64
	runningExecutions        map[string]string
	reportCallbacks          []func(CronExecutionRecord)
	jobsSeq                  uint64
	lastWrittenJobsSeq       uint64
	histSeq                  uint64
	lastWrittenHistSeq       uint64
	started                  bool
}

func isValidCronExpr(expr string) bool {
	if strings.TrimSpace(expr) == "" {
		return false
	}
	_, err := cron.ParseStandard(expr)
	return err == nil
}

func isValidTimezone(tz string) bool {
	if strings.TrimSpace(tz) == "" {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

func loadLocationOrDefault(tz string) *time.Location {
	if loc, err := time.LoadLocation(tz); err == nil {
		return loc
	}
	if loc, err := time.LoadLocation(defaultCronTimezone); err == nil {
		return loc
	}
	return time.FixedZone("Asia/Shanghai", 8*3600)
}

func nextCronTime(expr string, base time.Time, tz string) (time.Time, error) {
	sched, err := cron.ParseStandard(expr)
	if err != nil {
		return time.Time{}, err
	}
	loc := loadLocationOrDefault(tz)
	return sched.Next(base.In(loc)), nil
}

func NewCronScheduler(opts CronSchedulerOptions) *CronScheduler {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "."
	}
	baseDir := filepath.Join(home, ".gt")
	storageFile := opts.StorageFile
	if storageFile == "" {
		storageFile = filepath.Join(baseDir, "cron.json")
	}
	historyFile := opts.HistoryFile
	if historyFile == "" {
		historyFile = filepath.Join(filepath.Dir(storageFile), "schedule", "history.json")
	}
	cacheDir := opts.CacheDir
	if cacheDir == "" {
		cacheDir = filepath.Join(baseDir, "scripts", "cache")
	}
	tz := defaultCronTimezone
	if opts.ServerTimezone != "" && isValidTimezone(opts.ServerTimezone) {
		tz = opts.ServerTimezone
	}
	tm := opts.TaskManager
	if tm == nil {
		tm = NewTaskManager("", false)
	}

	s := &CronScheduler{
		storageFile:              storageFile,
		historyFile:              historyFile,
		cacheDir:                 cacheDir,
		taskManager:              tm,
		getScriptContent:         opts.GetScriptContent,
		ServerTimezone:           tz,
		jobs:                     map[string]CronJobConfig{},
		activeTimers:             map[string]*time.Timer{},
		lastScheduledTriggerTime: map[string]int64{},
		runningExecutions:        map[string]string{},
	}
	s.loadFromDisk()
	return s
}

func (s *CronScheduler) loadFromDisk() {
	if raw, err := os.ReadFile(s.storageFile); err == nil {
		var obj struct {
			ServerTimezone string          `json:"serverTimezone"`
			Jobs           []CronJobConfig `json:"jobs"`
		}
		var jobList []CronJobConfig
		if err := json.Unmarshal(raw, &obj); err == nil && (obj.Jobs != nil || obj.ServerTimezone != "") {
			if obj.ServerTimezone != "" && isValidTimezone(obj.ServerTimezone) {
				s.ServerTimezone = obj.ServerTimezone
			}
			jobList = obj.Jobs
		} else {
			_ = json.Unmarshal(raw, &jobList)
		}
		for _, job := range jobList {
			if job.ID != "" && isValidCronExpr(job.Cron) {
				job.Timezone = s.ServerTimezone
				if _, exists := s.jobs[job.ID]; !exists {
					s.jobOrder = append(s.jobOrder, job.ID)
				}
				s.jobs[job.ID] = job
			}
		}
	}

	if raw, err := os.ReadFile(s.historyFile); err == nil {
		var hist []CronExecutionRecord
		if err := json.Unmarshal(raw, &hist); err == nil {
			if len(hist) > maxCronHistory {
				hist = hist[len(hist)-maxCronHistory:]
			}
			s.history = hist
			for _, rec := range s.history {
				if rec.JobID != "" && rec.TriggerTime > s.lastScheduledTriggerTime[rec.JobID] {
					s.lastScheduledTriggerTime[rec.JobID] = rec.TriggerTime
				}
			}
		}
	}
}

type cronJobsSnapshot struct {
	seq            uint64
	storageFile    string
	serverTimezone string
	jobs           []CronJobConfig
}

type cronHistorySnapshot struct {
	seq         uint64
	historyFile string
	history     []CronExecutionRecord
}

func writeAtomicCronFile(path string, payload any) {
	dir := filepath.Dir(path)
	_ = os.MkdirAll(dir, 0o700)
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".cron.*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	_, wErr := tmp.Write(raw)
	cErr := tmp.Close()
	if wErr == nil && cErr == nil {
		if runtime.GOOS != "windows" {
			_ = os.Chmod(tmpName, 0o600)
		}
		if os.Rename(tmpName, path) == nil {
			return
		}
	}
	_ = os.Remove(tmpName)
}

func (s *CronScheduler) captureJobsSnapshotLocked() cronJobsSnapshot {
	s.jobsSeq++
	jobs := make([]CronJobConfig, 0, len(s.jobOrder))
	for _, id := range s.jobOrder {
		if j, ok := s.jobs[id]; ok {
			jobs = append(jobs, j)
		}
	}
	return cronJobsSnapshot{
		seq:            s.jobsSeq,
		storageFile:    s.storageFile,
		serverTimezone: s.ServerTimezone,
		jobs:           jobs,
	}
}

func (s *CronScheduler) persistJobsSnapshot(snap cronJobsSnapshot) {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	if snap.seq <= s.lastWrittenJobsSeq {
		return
	}
	writeAtomicCronFile(snap.storageFile, map[string]any{
		"serverTimezone": snap.serverTimezone,
		"jobs":           snap.jobs,
	})
	s.lastWrittenJobsSeq = snap.seq
}

func (s *CronScheduler) captureHistorySnapshotLocked() cronHistorySnapshot {
	s.histSeq++
	hist := make([]CronExecutionRecord, len(s.history))
	copy(hist, s.history)
	return cronHistorySnapshot{
		seq:         s.histSeq,
		historyFile: s.historyFile,
		history:     hist,
	}
}

func (s *CronScheduler) persistHistorySnapshot(snap cronHistorySnapshot) {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	if snap.seq <= s.lastWrittenHistSeq {
		return
	}
	writeAtomicCronFile(snap.historyFile, snap.history)
	s.lastWrittenHistSeq = snap.seq
}

func (s *CronScheduler) addHistoryLocked(rec CronExecutionRecord) cronHistorySnapshot {
	s.history = append([]CronExecutionRecord{rec}, s.history...)
	if len(s.history) > maxCronHistory {
		s.history = s.history[:maxCronHistory]
	}
	return s.captureHistorySnapshotLocked()
}

func (s *CronScheduler) emitReport(rec CronExecutionRecord) {
	s.mu.Lock()
	cbs := append([]func(CronExecutionRecord){}, s.reportCallbacks...)
	s.mu.Unlock()
	for _, cb := range cbs {
		if cb != nil {
			cb(rec)
		}
	}
}

func (s *CronScheduler) OnReport(fn func(CronExecutionRecord)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	s.reportCallbacks = append(s.reportCallbacks, fn)
	s.mu.Unlock()
}

func (s *CronScheduler) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = true
	for _, id := range s.jobOrder {
		if job, ok := s.jobs[id]; ok && job.Status == "active" {
			s.scheduleJobLocked(id, 0)
		}
	}
}

func (s *CronScheduler) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = false
	for id, t := range s.activeTimers {
		t.Stop()
		delete(s.activeTimers, id)
	}
}

func (s *CronScheduler) SyncJobs(jobs []CronJobConfig, serverTimezone string) {
	s.mu.Lock()

	if serverTimezone != "" && isValidTimezone(serverTimezone) {
		s.ServerTimezone = serverTimezone
	}
	for id, t := range s.activeTimers {
		t.Stop()
		delete(s.activeTimers, id)
	}

	prevCrons := make(map[string]string, len(s.jobs))
	for id, j := range s.jobs {
		prevCrons[id] = j.Cron
	}

	s.jobs = map[string]CronJobConfig{}
	s.jobOrder = nil
	for _, job := range jobs {
		if job.ID == "" || !isValidCronExpr(job.Cron) {
			continue
		}
		job.Timezone = s.ServerTimezone
		if job.Concurrency == "" {
			job.Concurrency = "forbid"
		}
		if job.Status == "" {
			job.Status = "active"
		}
		if _, exists := s.jobs[job.ID]; !exists {
			s.jobOrder = append(s.jobOrder, job.ID)
		}
		s.jobs[job.ID] = job
	}

	for id := range s.lastScheduledTriggerTime {
		nj, ok := s.jobs[id]
		if !ok || nj.Cron != prevCrons[id] {
			delete(s.lastScheduledTriggerTime, id)
		}
	}

	snap := s.captureJobsSnapshotLocked()
	if s.started {
		for _, id := range s.jobOrder {
			if j, ok := s.jobs[id]; ok && j.Status == "active" {
				s.scheduleJobLocked(id, 0)
			}
		}
	}
	s.mu.Unlock()

	s.persistJobsSnapshot(snap)
}

func (s *CronScheduler) GetJobs() []CronJobConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CronJobConfig, 0, len(s.jobOrder))
	for _, id := range s.jobOrder {
		if j, ok := s.jobs[id]; ok {
			out = append(out, j)
		}
	}
	return out
}

func (s *CronScheduler) GetSummaries() []CronJobSummary {
	s.mu.Lock()
	defer s.mu.Unlock()

	nowMs := time.Now().UnixMilli()
	out := make([]CronJobSummary, 0, len(s.jobOrder))
	for _, id := range s.jobOrder {
		job, ok := s.jobs[id]
		if !ok {
			continue
		}
		job.Timezone = s.ServerTimezone
		var nextRun *int64
		if job.Status == "active" {
			lastTrig := s.lastScheduledTriggerTime[job.ID]
			baseMs := nowMs
			if lastTrig > 0 && lastTrig+1000 > baseMs {
				baseMs = lastTrig + 1000
			}
			if nxt, err := nextCronTime(job.Cron, time.UnixMilli(baseMs), s.ServerTimezone); err == nil {
				ms := nxt.UnixMilli()
				nextRun = &ms
			}
		}

		var lastExec *CronExecutionRecord
		for i := range s.history {
			if s.history[i].JobID == job.ID {
				copyRec := s.history[i]
				lastExec = &copyRec
				break
			}
		}

		out = append(out, CronJobSummary{
			CronJobConfig: job,
			NextRunTime:   nextRun,
			LastExecution: lastExec,
		})
	}
	return out
}

func (s *CronScheduler) GetExecutionHistory(jobID string, limit int) []CronExecutionRecord {
	if limit <= 0 {
		limit = 20
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CronExecutionRecord, 0, limit)
	for _, rec := range s.history {
		if jobID != "" && rec.JobID != jobID {
			continue
		}
		out = append(out, rec)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func (s *CronScheduler) scheduleJobLocked(jobID string, minAfterMs int64) {
	job, ok := s.jobs[jobID]
	if !ok || job.Status != "active" {
		return
	}
	if old, exists := s.activeTimers[jobID]; exists {
		old.Stop()
		delete(s.activeTimers, jobID)
	}

	nowMs := time.Now().UnixMilli()
	baseMs := nowMs
	if minAfterMs > baseMs {
		baseMs = minAfterMs
	}
	if lastTrig := s.lastScheduledTriggerTime[jobID]; lastTrig > 0 && lastTrig+1000 > baseMs {
		baseMs = lastTrig + 1000
	}

	nextDate, err := nextCronTime(job.Cron, time.UnixMilli(baseMs), s.ServerTimezone)
	if err != nil {
		return
	}
	nextMs := nextDate.UnixMilli()
	delay := time.Duration(nextMs-nowMs) * time.Millisecond
	if delay < 0 {
		delay = 0
	}
	const maxTimeout = 24 * 24 * time.Hour
	if delay > maxTimeout {
		delay = maxTimeout
	}

	var self *time.Timer
	self = time.AfterFunc(delay, func() {
		s.mu.Lock()
		if s.activeTimers[jobID] == self {
			delete(s.activeTimers, jobID)
		}
		started := s.started
		s.mu.Unlock()

		if time.Now().UnixMilli() < nextMs {
			if started {
				s.mu.Lock()
				if s.started {
					s.scheduleJobLocked(jobID, 0)
				}
				s.mu.Unlock()
			}
			return
		}

		_ = s.executeJob(jobID, "scheduled", nextMs)

		s.mu.Lock()
		if s.started {
			if j, exists := s.jobs[jobID]; exists && j.Status == "active" {
				s.scheduleJobLocked(jobID, nextMs+1000)
			}
		}
		s.mu.Unlock()
	})
	s.activeTimers[jobID] = self
}

func (s *CronScheduler) TriggerJob(jobID string) CronExecutionRecord {
	return s.executeJob(jobID, "manual", 0)
}

func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }

func (s *CronScheduler) executeJob(jobID, mode string, triggerTime int64) CronExecutionRecord {
	now := time.Now().UnixMilli()
	planTrig := triggerTime
	if planTrig == 0 {
		planTrig = now
	}

	s.mu.Lock()
	job, exists := s.jobs[jobID]
	if !exists {
		rec := CronExecutionRecord{
			ExecutionID: fmt.Sprintf("cron_%s_%d", jobID, now),
			JobID:       jobID,
			JobName:     jobID,
			TriggerTime: planTrig,
			StartTime:   now,
			EndTime:     int64Ptr(now),
			Status:      "failed",
			ExitCode:    intPtr(1),
			Error:       fmt.Sprintf(`Job "%s" not found`, jobID),
			DurationMs:  0,
		}
		histSnap := s.addHistoryLocked(rec)
		s.mu.Unlock()
		s.persistHistorySnapshot(histSnap)
		s.emitReport(rec)
		return rec
	}

	if mode == "scheduled" && triggerTime > 0 {
		if prev := s.lastScheduledTriggerTime[job.ID]; prev >= triggerTime {
			s.mu.Unlock()
			return CronExecutionRecord{
				ExecutionID: fmt.Sprintf("cron_%s_%d", job.ID, now),
				JobID:       job.ID,
				JobName:     job.Name,
				TriggerTime: planTrig,
				StartTime:   now,
				EndTime:     int64Ptr(now),
				Status:      "skipped",
				Error:       fmt.Sprintf("Skipped: scheduled trigger time %d has already been executed", triggerTime),
			}
		}
		s.lastScheduledTriggerTime[job.ID] = triggerTime
	}

	if mode == "scheduled" && job.Status == "paused" {
		s.mu.Unlock()
		return CronExecutionRecord{
			ExecutionID: fmt.Sprintf("cron_%s_%d", job.ID, now),
			JobID:       job.ID,
			JobName:     job.Name,
			TriggerTime: planTrig,
			StartTime:   now,
			EndTime:     int64Ptr(now),
			Status:      "skipped",
			Error:       fmt.Sprintf(`Skipped: job "%s" is paused`, job.Name),
		}
	}

	if job.Concurrency == "forbid" {
		if activeExecID, running := s.runningExecutions[job.ID]; running {
			taskRes, _ := s.taskManager.GetTask(activeExecID, 0)
			if taskRes != nil && taskRes["status"] == "running" {
				rec := CronExecutionRecord{
					ExecutionID: fmt.Sprintf("cron_%s_%d", job.ID, now),
					JobID:       job.ID,
					JobName:     job.Name,
					TriggerTime: planTrig,
					StartTime:   now,
					EndTime:     int64Ptr(now),
					Status:      "skipped",
					Error:       fmt.Sprintf("Skipped: previous execution %s is still running", activeExecID),
				}
				histSnap := s.addHistoryLocked(rec)
				s.mu.Unlock()
				s.persistHistorySnapshot(histSnap)
				s.emitReport(rec)
				return rec
			}
		}
	}

	executionID := fmt.Sprintf("cron_%s_%d", job.ID, now)
	if job.Concurrency == "allow" {
		executionID = fmt.Sprintf("cron_%s_%d_%d", job.ID, now, cronExecSeq.Add(1))
	} else if _, already := s.runningExecutions[job.ID]; already {
		executionID = fmt.Sprintf("cron_%s_%d_%d", job.ID, now, cronExecSeq.Add(1))
	}
	s.runningExecutions[job.ID] = executionID
	cacheDir := s.cacheDir
	getScript := s.getScriptContent
	s.mu.Unlock()

	failAndReport := func(errMsg string) CronExecutionRecord {
		s.mu.Lock()
		delete(s.runningExecutions, job.ID)
		rec := CronExecutionRecord{
			ExecutionID: executionID,
			JobID:       job.ID,
			JobName:     job.Name,
			TriggerTime: planTrig,
			StartTime:   now,
			EndTime:     int64Ptr(time.Now().UnixMilli()),
			Status:      "failed",
			ExitCode:    intPtr(1),
			Error:       errMsg,
		}
		histSnap := s.addHistoryLocked(rec)
		s.mu.Unlock()
		s.persistHistorySnapshot(histSnap)
		s.emitReport(rec)
		return rec
	}

	commandToRun := ""
	if job.Source == "hub" {
		scriptName := job.ScriptName
		if scriptName == "" {
			return failAndReport("Hub script source specified but scriptName is missing")
		}
		resolvedCacheDir, _ := filepath.Abs(cacheDir)
		scriptPath, _ := filepath.Abs(filepath.Join(resolvedCacheDir, scriptName))
		if scriptName == "." ||
			scriptName == ".." ||
			strings.Contains(scriptName, "..") ||
			!validScriptNameRe.MatchString(scriptName) ||
			!strings.HasPrefix(scriptPath, resolvedCacheDir+string(filepath.Separator)) {
			return failAndReport(fmt.Sprintf(`Invalid script name: "%s"`, scriptName))
		}

		if getScript != nil {
			content, err := getScript(scriptName)
			if err == nil {
				dir := filepath.Dir(scriptPath)
				_ = os.MkdirAll(dir, 0o755)
				if tmp, tmpErr := os.CreateTemp(dir, ".script.*.tmp"); tmpErr == nil {
					tmpName := tmp.Name()
					_, wErr := tmp.Write([]byte(content))
					cErr := tmp.Close()
					if wErr == nil && cErr == nil {
						if runtime.GOOS != "windows" {
							_ = os.Chmod(tmpName, 0o755)
						}
						if os.Rename(tmpName, scriptPath) != nil {
							_ = os.Remove(tmpName)
						}
					} else {
						_ = os.Remove(tmpName)
					}
				}
			} else if _, statErr := os.Stat(scriptPath); statErr != nil {
				return failAndReport(fmt.Sprintf(`Failed to fetch hub script "%s": %v`, scriptName, err))
			}
		} else if _, statErr := os.Stat(scriptPath); statErr != nil {
			return failAndReport(fmt.Sprintf(`Script "%s" not found in local cache`, scriptName))
		}

		quotedArgs := make([]string, 0, len(job.ScriptArgs))
		for _, a := range job.ScriptArgs {
			if runtime.GOOS == "windows" {
				quotedArgs = append(quotedArgs, `"`+strings.ReplaceAll(a, `"`, `""`)+`"`)
			} else {
				quotedArgs = append(quotedArgs, client.QuoteShellArg(a))
			}
		}
		if len(quotedArgs) > 0 {
			commandToRun = fmt.Sprintf(`"%s" %s`, scriptPath, strings.Join(quotedArgs, " "))
		} else {
			commandToRun = fmt.Sprintf(`"%s"`, scriptPath)
		}
	} else {
		commandToRun = job.Command
		if strings.TrimSpace(commandToRun) == "" {
			return failAndReport("No command specified for cron job")
		}
	}

	doneCh := make(chan CronExecutionRecord, 1)
	startRes, err := s.taskManager.StartTask(TaskStartOpts{
		TaskID:              executionID,
		Command:             commandToRun,
		Cwd:                 job.Cwd,
		TimeoutMs:           job.TimeoutMs,
		Env:                 job.Env,
		IncludeFinishOutput: true,
		OnFinish: func(ev TaskFinishedEvent) {
			status := "completed"
			switch {
			case ev.Status == "timeout":
				status = "timeout"
			case ev.Status == "failed" || (ev.ExitCode != nil && *ev.ExitCode != 0):
				status = "failed"
			case ev.Status == "completed":
				status = "completed"
			default:
				status = "failed"
			}

			errMsg := ""
			if status != "completed" {
				errMsg = strings.TrimSpace(ev.Stderr)
			}

			rec := CronExecutionRecord{
				ExecutionID: executionID,
				JobID:       job.ID,
				JobName:     job.Name,
				TriggerTime: planTrig,
				StartTime:   ev.StartTime,
				EndTime:     int64Ptr(ev.EndTime),
				Status:      status,
				ExitCode:    ev.ExitCode,
				Error:       errMsg,
				DurationMs:  ev.DurationMs,
			}

			s.mu.Lock()
			if cur, ok := s.runningExecutions[job.ID]; ok && cur == executionID {
				delete(s.runningExecutions, job.ID)
			}
			histSnap := s.addHistoryLocked(rec)
			s.mu.Unlock()
			s.persistHistorySnapshot(histSnap)
			s.emitReport(rec)
			doneCh <- rec
		},
	})
	if err != nil {
		return failAndReport(err.Error())
	}
	if ok, _ := startRes["success"].(bool); !ok {
		errText, _ := startRes["error"].(string)
		if errText == "" {
			errText = "Failed to spawn task process"
		}
		return failAndReport(errText)
	}

	return <-doneCh
}
