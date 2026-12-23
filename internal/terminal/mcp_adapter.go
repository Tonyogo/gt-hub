package terminal

import (
	"context"

	"github.com/Tonyogo/gt-hub/internal/mcp"
)

type DirectMCPAdapter struct {
	hm   *HostManager
	exec *ExecService
	file *FileService
	cron *CronService
}

func NewDirectMCPAdapter(hm *HostManager, exec *ExecService, file *FileService, cron *CronService) *DirectMCPAdapter {
	return &DirectMCPAdapter{
		hm:   hm,
		exec: exec,
		file: file,
		cron: cron,
	}
}

func (a *DirectMCPAdapter) ListNodes(_ context.Context) ([]mcp.HostEntry, error) {
	hosts := a.hm.GetHosts()
	out := make([]mcp.HostEntry, 0, len(hosts))
	for _, h := range hosts {
		online := h.Status == "online"
		extra := map[string]any{
			"lastSeen": h.LastSeen,
			"type":     h.Type,
		}
		if h.Version != "" {
			extra["version"] = h.Version
		}
		out = append(out, mcp.HostEntry{
			ID:       h.ID,
			Name:     h.Name,
			Hostname: h.Hostname,
			IP:       h.IP,
			Platform: h.Platform,
			Status:   h.Status,
			Online:   &online,
			Extra:    extra,
		})
	}
	return out, nil
}

func (a *DirectMCPAdapter) StartExec(ctx context.Context, hostID string, opts mcp.ExecOptions) (map[string]any, error) {
	startOpts := StartExecutionOptions{
		Command: opts.Command,
		Cwd:     opts.Cwd,
		Env:     opts.Env,
		Stdin:   opts.Stdin,
	}
	if opts.TimeoutMs != nil {
		startOpts.TimeoutMs = *opts.TimeoutMs
	}
	if opts.WaitMs != nil {
		startOpts.WaitMs = *opts.WaitMs
	}
	return a.exec.StartExecution(ctx, hostID, startOpts), nil
}

func (a *DirectMCPAdapter) GetExecStatus(ctx context.Context, hostID, taskID string, offset *int) (map[string]any, error) {
	off := 0
	if offset != nil {
		off = *offset
	}
	return a.exec.GetExecutionStatus(ctx, hostID, taskID, off), nil
}

func (a *DirectMCPAdapter) KillExec(ctx context.Context, hostID, taskID, signal string) (map[string]any, error) {
	if signal == "" {
		signal = "SIGTERM"
	}
	return a.exec.KillExecution(ctx, hostID, taskID, signal), nil
}

func (a *DirectMCPAdapter) ListExec(ctx context.Context, hostID string, limit *int) (map[string]any, error) {
	lim := 20
	if limit != nil {
		lim = *limit
	}
	return a.exec.ListExecutions(ctx, hostID, lim), nil
}

func (a *DirectMCPAdapter) ListFiles(ctx context.Context, hostID, targetPath string) (map[string]any, error) {
	return a.file.ListFiles(ctx, hostID, targetPath), nil
}

func (a *DirectMCPAdapter) ReadFileContent(ctx context.Context, hostID, targetPath string) (map[string]any, error) {
	return a.file.ReadFileContent(ctx, hostID, targetPath), nil
}

func (a *DirectMCPAdapter) SaveFileContent(ctx context.Context, hostID, targetPath, content string) (map[string]any, error) {
	return a.file.SaveFileContent(ctx, hostID, targetPath, content), nil
}

func (a *DirectMCPAdapter) CreateDirectory(ctx context.Context, hostID, parentPath, dirName string) (map[string]any, error) {
	return a.file.CreateDirectory(ctx, hostID, parentPath, dirName), nil
}

func (a *DirectMCPAdapter) DeleteItem(ctx context.Context, hostID, targetPath string) (map[string]any, error) {
	return a.file.DeleteItem(ctx, hostID, targetPath), nil
}

func (a *DirectMCPAdapter) RenameFile(ctx context.Context, hostID, oldPath, newPath string) (map[string]any, error) {
	return a.file.RenameFile(ctx, hostID, oldPath, newPath), nil
}

func (a *DirectMCPAdapter) ListCronJobs(_ context.Context, hostID string) (map[string]any, error) {
	jobs, err := a.cron.GetJobs(hostID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"success": true, "data": jobs}, nil
}

func (a *DirectMCPAdapter) AddCronJob(_ context.Context, hostID string, body map[string]any) (map[string]any, error) {
	job, err := a.cron.AddJob(hostID, body)
	if err != nil {
		return nil, err
	}
	return map[string]any{"success": true, "data": job}, nil
}

func (a *DirectMCPAdapter) UpdateCronJob(_ context.Context, hostID, jobID string, body map[string]any) (map[string]any, error) {
	job, err := a.cron.UpdateJob(hostID, jobID, body)
	if err != nil {
		return nil, err
	}
	return map[string]any{"success": true, "data": job}, nil
}

func (a *DirectMCPAdapter) DeleteCronJob(_ context.Context, hostID, jobID string) (map[string]any, error) {
	ok, err := a.cron.DeleteJob(hostID, jobID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"success": ok}, nil
}

func (a *DirectMCPAdapter) TriggerCronJob(_ context.Context, hostID, jobID string) (map[string]any, error) {
	if err := a.cron.TriggerJob(hostID, jobID); err != nil {
		return nil, err
	}
	return map[string]any{"success": true}, nil
}

func (a *DirectMCPAdapter) GetCronJobLogs(_ context.Context, hostID, jobID string, offset *int) (map[string]any, error) {
	off := 0
	if offset != nil {
		off = *offset
	}
	return a.cron.GetJobLogs(hostID, jobID, off)
}
