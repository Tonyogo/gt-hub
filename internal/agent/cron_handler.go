package agent

import (
	"encoding/json"
)

func HandleCronControl(control map[string]any, scheduler *CronScheduler, sendControl func(map[string]any, string)) {
	send := func(payload map[string]any) {
		if sendControl == nil {
			return
		}
		pktID := strVal(payload, "requestId")
		if pktID == "" {
			pktID = strVal(payload, "jobId")
		}
		sendControl(payload, pktID)
	}

	if scheduler == nil {
		send(map[string]any{
			"type":  "cron_error",
			"error": "CronScheduler is not initialized",
		})
		return
	}

	typ := strVal(control, "type")
	switch typ {
	case "cron_sync":
		var jobs []CronJobConfig
		if rawJobs, ok := control["jobs"]; ok && rawJobs != nil {
			if encoded, err := json.Marshal(rawJobs); err == nil {
				_ = json.Unmarshal(encoded, &jobs)
			}
		}
		tz := strVal(control, "serverTimezone")
		scheduler.SyncJobs(jobs, tz)
		send(map[string]any{
			"type":    "cron_sync_res",
			"success": true,
			"count":   len(jobs),
		})

	case "cron_trigger":
		jobID := strVal(control, "jobId")
		reqID := strVal(control, "requestId")
		rec := scheduler.TriggerJob(jobID)
		send(map[string]any{
			"type":      "cron_trigger_res",
			"requestId": reqID,
			"success":   rec.Status != "failed",
			"record":    rec,
		})

	case "cron_list":
		reqID := strVal(control, "requestId")
		summaries := scheduler.GetSummaries()
		send(map[string]any{
			"type":      "cron_list_res",
			"requestId": reqID,
			"summaries": summaries,
		})

	case "cron_history":
		reqID := strVal(control, "requestId")
		jobID := strVal(control, "jobId")
		limit := 20
		if l, ok := int64Val(control, "limit"); ok && l > 0 {
			limit = int(l)
		}
		history := scheduler.GetExecutionHistory(jobID, limit)
		send(map[string]any{
			"type":      "cron_history_res",
			"requestId": reqID,
			"history":   history,
		})
	}
}
