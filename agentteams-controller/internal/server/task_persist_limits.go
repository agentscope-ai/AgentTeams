package server

import (
	"context"
	"maps"
	"net/url"
	"time"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func deadlineExpired(value string, now time.Time) bool {
	end, err := time.Parse(time.RFC3339Nano, value)
	return err != nil || !now.Before(end)
}

func persistStopped(watch map[string]any, now time.Time) bool {
	deadline := coordinationString(watch, "deadline")
	return watch["state"] == "budget_reached" || (deadline != "" && deadlineExpired(deadline, now))
}

func persistView(task map[string]any) map[string]any {
	watch := coordinationMap(task, "persist")
	if watch["state"] != "budget_reached" && persistStopped(watch, time.Now()) {
		watch = maps.Clone(watch)
		watch["state"] = "expired"
	}
	if watch == nil {
		return nil
	}
	return progressWatch(watch, progressGroups(task))
}

// Only count model generations. Parent spans may repeat their children's usage.
// Missing or partial usage cannot authorize continued autonomous work.
func persistUsage(rows []map[string]any) (int64, bool) {
	var total int64
	for _, row := range rows {
		if row["type"] != "GENERATION" {
			continue
		}
		n, ok := nonnegativeMetric(row, "sum_totalTokens")
		minimum, known := nonnegativeMetric(row, "min_totalTokens")
		if !known || !ok || minimum == 0 || n < minimum || n > 9007199254740991-total {
			return 0, false
		}
		total += n
	}
	return total, true
}

func (h *TaskHandler) checkPersistBudget(ctx context.Context, caller *authpkg.CallerIdentity, task, watch map[string]any) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	watch["state"] = "usage_unavailable"
	config, err := h.langfuseConfiguration(ctx)
	if err != nil {
		return
	}
	workers, err := h.traceWorkers(ctx, caller)
	if err != nil || len(workers) == 0 {
		return
	}
	id := coordinationString(task, "task_id")
	from := coordinationString(watch, "meterFrom")
	to := time.Now().UTC().Format(time.RFC3339Nano)
	params := url.Values{"tags": {"agentteams", "main_task:" + id}, "fields": {"core"}, "fromTimestamp": {from}, "toTimestamp": {to}}
	params.Set("filter", traceWorkerFilter(workers, params))
	traces, err := config.readPages(ctx, "traces", params)
	if err != nil {
		return
	}
	var ids []string
	seen := map[string]bool{}
	for _, trace := range traces {
		key := str(trace["id"])
		if !traceIDPattern.MatchString(key) || !traceIsVisible(trace, workers) || traceIdentity(trace, "main_task") != id ||
			(traceIdentity(trace, "team") != task["team_id"] && traceIdentity(trace, "team") != caller.Team) {
			return
		}
		if !seen[key] {
			seen[key] = true
			ids = append(ids, key)
		}
	}
	rows, err := config.traceBrowseMetrics(ctx, ids, from, to)
	if err != nil {
		return
	}
	for _, row := range rows {
		delete(seen, str(row["traceId"]))
	}
	if len(seen) != 0 {
		return
	}
	applyPersistUsage(watch, rows)
}

func applyPersistUsage(watch map[string]any, rows []map[string]any) {
	total, complete := persistUsage(rows)
	previous, _ := nonnegativeMetric(watch, "tokensUsed")
	budget, ok := nonnegativeMetric(watch, "maxTokens")
	if !complete || !ok || total < previous || (watch["lastWake"] != nil && total == previous) {
		watch["state"] = "usage_unavailable"
		return
	}
	watch["tokensUsed"] = float64(total)
	watch["state"] = "tracking"
	if total >= budget {
		watch["state"] = "budget_reached"
	}
}
