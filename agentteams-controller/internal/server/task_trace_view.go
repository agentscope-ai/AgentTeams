package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"golang.org/x/sync/errgroup"
)

const taskTraceTimelinePageSize = 25
const taskTraceTimelineBatchSize = 100
const taskTraceMetricsBatchSize = 12

var taskSpanIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type taskTraceViewRequest struct {
	mode, agent, traceID, spanID string
	page, tracePage              int
	infrastructure               bool
	asOf                         time.Time
}

func parseTaskTraceView(values url.Values) (taskTraceViewRequest, error) {
	v := taskTraceViewRequest{mode: values.Get("view"), agent: values.Get("agent"), traceID: values.Get("trace_id"), spanID: values.Get("span_id"), page: 1, tracePage: 1}
	if v.mode == "" {
		v.mode = "summary"
	}
	if raw := values.Get("as_of"); raw != "" {
		cutoff, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil || cutoff.After(time.Now()) || v.mode == "summary" {
			return v, fmt.Errorf("invalid snapshot timestamp")
		}
		v.asOf = cutoff.UTC()
	}
	for _, param := range []struct {
		name   string
		target *int
	}{{"page", &v.page}, {"trace_page", &v.tracePage}} {
		if raw := values.Get(param.name); raw != "" {
			i, err := strconv.Atoi(raw)
			if err != nil || i < 1 || i > 10000 {
				return v, fmt.Errorf("invalid %s", param.name)
			}
			*param.target = i
		}
	}
	switch values.Get("infrastructure") {
	case "true":
		v.infrastructure = true
	case "", "false":
	default:
		return v, fmt.Errorf("invalid infrastructure flag")
	}
	switch v.mode {
	case "summary":
	case "timeline":
		if v.agent == "" || len(v.agent) > 253 || strings.ContainsAny(v.agent, "\x00\r\n") {
			return v, fmt.Errorf("invalid agent")
		}
	case "span":
		if !traceIDPattern.MatchString(v.traceID) || !taskSpanIDPattern.MatchString(v.spanID) {
			return v, fmt.Errorf("invalid trace or span ID")
		}
	default:
		return v, fmt.Errorf("invalid trace view")
	}
	return v, nil
}

type taskAgentUsage struct {
	Agent        string `json:"agent"`
	Traces       int    `json:"traces"`
	Tokens       int64  `json:"tokens"`
	ModelCalls   int64  `json:"model_calls"`
	ToolCalls    int64  `json:"tool_calls"`
	FailedTools  int64  `json:"failed_tools"`
	ErrorSpans   int64  `json:"error_spans"`
	FirstTraceAt string `json:"first_trace_at,omitempty"`
	LastTraceAt  string `json:"last_trace_at,omitempty"`
}

type taskTraceOverview struct {
	TaskID           string            `json:"task_id"`
	TeamID           string            `json:"team_id"`
	AsOf             string            `json:"as_of"`
	Agents           []*taskAgentUsage `json:"agents"`
	Total            taskAgentUsage    `json:"total"`
	MetricsAvailable bool              `json:"metrics_available"`
	ScopePartial     bool              `json:"scope_partial"`
}

func taskTraceMetricsFilter(ids []string) map[string]any {
	return map[string]any{"column": "traceId", "type": "stringOptions", "operator": "any of", "value": ids}
}

func scopeTraceTime(group *taskAgentUsage, value string) {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return
	}
	if prev, err := time.Parse(time.RFC3339Nano, group.FirstTraceAt); err != nil || t.Before(prev) {
		group.FirstTraceAt = value
	}
	if prev, err := time.Parse(time.RFC3339Nano, group.LastTraceAt); err != nil || t.After(prev) {
		group.LastTraceAt = value
	}
}

func nonnegativeMetric(row map[string]any, key string) (int64, bool) {
	switch v := row[key].(type) {
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil && n >= 0
	case float64:
		if v < 0 || v > 9007199254740991 || v != float64(int64(v)) {
			return 0, false
		}
		return int64(v), true
	default:
		return 0, false
	}
}

func (config langfuseQuery) taskOverviewMetrics(ctx context.Context, ids []string, from, to string) ([]map[string]any, error) {
	batches := make([][]map[string]any, (len(ids)+taskTraceMetricsBatchSize-1)/taskTraceMetricsBatchSize)
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	for start := 0; start < len(ids); start += taskTraceMetricsBatchSize {
		i, batch := start/taskTraceMetricsBatchSize, ids[start:min(start+taskTraceMetricsBatchSize, len(ids))]
		group.Go(func() error {
			query := map[string]any{"view": "observations", "dimensions": []map[string]string{{"field": "traceId"}, {"field": "type"}, {"field": "level"}},
				"metrics": []map[string]string{{"measure": "count", "aggregation": "count"}, {"measure": "totalTokens", "aggregation": "sum"}, {"measure": "totalTokens", "aggregation": "min"}},
				"filters": []map[string]any{taskTraceMetricsFilter(batch)}, "fromTimestamp": from, "toTimestamp": to}
			payload, _ := json.Marshal(query)
			var result struct {
				Data []map[string]any `json:"data"`
			}
			if err := config.get(ctx, "metrics?"+url.Values{"query": {string(payload)}}.Encode(), &result); err != nil {
				return err
			}
			if result.Data == nil {
				return fmt.Errorf("invalid Langfuse metric response")
			}
			allowed := make(map[string]bool, len(batch))
			for _, id := range batch {
				allowed[id] = true
			}
			seen := map[[3]string]bool{}
			for _, row := range result.Data {
				key := [3]string{str(row["traceId"]), str(row["type"]), str(row["level"])}
				if !allowed[key[0]] || key[1] == "" || seen[key] {
					return fmt.Errorf("invalid Langfuse metric scope or dimensions")
				}
				if _, ok := nonnegativeMetric(row, "count_count"); !ok {
					return fmt.Errorf("invalid Langfuse observation count")
				}
				if row["sum_totalTokens"] != nil {
					if _, ok := nonnegativeMetric(row, "sum_totalTokens"); !ok {
						return fmt.Errorf("invalid Langfuse token count")
					}
				}
				seen[key] = true
			}
			batches[i] = result.Data
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	var rows []map[string]any
	for _, batch := range batches {
		rows = append(rows, batch...)
	}
	return rows, nil
}

func makeTaskTraceOverview(ctx context.Context, config langfuseQuery, bundle taskTraceBundle, ids []string, visible map[string]map[string]any) taskTraceOverview {
	summary := taskTraceOverview{TaskID: bundle.TaskID, TeamID: bundle.TeamID, AsOf: bundle.QueriedAt, Agents: []*taskAgentUsage{}, Total: taskAgentUsage{Traces: len(ids)}, MetricsAvailable: true}
	groups := map[string]*taskAgentUsage{}
	for _, id := range ids {
		trace := visible[id]
		agent := str(trace["userId"])
		if groups[agent] == nil {
			groups[agent] = &taskAgentUsage{Agent: agent}
			summary.Agents = append(summary.Agents, groups[agent])
		}
		g := groups[agent]
		g.Traces++
		scopeTraceTime(g, str(trace["timestamp"]))
		scopeTraceTime(&summary.Total, str(trace["timestamp"]))
		if traceIdentity(trace, "task") == "" {
			summary.ScopePartial = true
		}
	}
	// The small time margin covers traces created a little after their first span.
	// No bodies are fetched even when the aggregate is unavailable.
	from := time.Unix(0, 0).UTC()
	if earliest, err := time.Parse(time.RFC3339Nano, summary.Total.FirstTraceAt); err == nil {
		from = earliest.Add(-24 * time.Hour)
	}
	metricsCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	rows, err := config.taskOverviewMetrics(metricsCtx, ids, from.Format(time.RFC3339Nano), bundle.QueriedAt)
	if err != nil {
		summary.MetricsAvailable = false
	}
	for _, m := range rows {
		g := groups[str(visible[str(m["traceId"])]["userId"])]
		n, _ := nonnegativeMetric(m, "count_count")
		failed := str(m["level"]) == "ERROR"
		for _, x := range []*taskAgentUsage{g, &summary.Total} {
			switch str(m["type"]) {
			case "GENERATION":
				tokens, _ := nonnegativeMetric(m, "sum_totalTokens")
				x.ModelCalls += n
				x.Tokens += tokens
			case "TOOL":
				x.ToolCalls += n
				if failed {
					x.FailedTools += n
				}
			}
			if failed {
				x.ErrorSpans += n
			}
		}
	}
	sort.Slice(summary.Agents, func(i, j int) bool {
		a, b := summary.Agents[i], summary.Agents[j]
		if a.Tokens != b.Tokens {
			return a.Tokens > b.Tokens
		}
		return a.Agent < b.Agent
	})
	return summary
}

type taskTraceTimelineStep struct {
	Model    string `json:"model,omitempty"`
	ID       string `json:"id"`
	TraceID  string `json:"traceId"`
	ParentID string `json:"parentObservationId,omitempty"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Level    string `json:"level,omitempty"`
	Start    string `json:"startTime"`
	End      string `json:"endTime,omitempty"`
	Tokens   *int64 `json:"tokens,omitempty"`
}

type taskTraceTimeline struct {
	Agent      string                  `json:"agent"`
	Page       int                     `json:"page"`
	TotalPages int                     `json:"total_pages"`
	TracePage  int                     `json:"trace_page"`
	TracePages int                     `json:"trace_pages"`
	Steps      []taskTraceTimelineStep `json:"steps"`
}

func (config langfuseQuery) taskTimeline(ctx context.Context, view taskTraceViewRequest, ids []string, to string) (taskTraceTimeline, error) {
	result := taskTraceTimeline{Agent: view.agent, Page: view.page, TracePage: view.tracePage, TracePages: (len(ids) + taskTraceTimelineBatchSize - 1) / taskTraceTimelineBatchSize, Steps: []taskTraceTimelineStep{}}
	start := (view.tracePage - 1) * taskTraceTimelineBatchSize
	if start >= len(ids) {
		return result, nil
	}
	ids = ids[start:min(start+taskTraceTimelineBatchSize, len(ids))]
	filters := []map[string]any{taskTraceMetricsFilter(ids)}
	if !view.infrastructure {
		filters = append(filters, map[string]any{"type": "string", "column": "name", "operator": "does not contain", "value": "http.request"})
	}
	filter, _ := json.Marshal(filters)
	query := url.Values{"filter": {string(filter)}, "page": {strconv.Itoa(view.page)}, "limit": {strconv.Itoa(taskTraceTimelinePageSize)}, "toStartTime": {to}}
	var response struct {
		Data []map[string]any `json:"data"`
		Meta struct {
			TotalPages *int `json:"totalPages"`
		} `json:"meta"`
	}
	if err := config.get(ctx, "observations?"+query.Encode(), &response); err != nil {
		return result, err
	}
	if response.Meta.TotalPages == nil || *response.Meta.TotalPages < 0 || len(response.Data) > taskTraceTimelinePageSize {
		return result, fmt.Errorf("invalid Langfuse timeline page")
	}
	result.TotalPages = *response.Meta.TotalPages
	allowed := map[string]bool{}
	for _, id := range ids {
		allowed[id] = true
	}
	for _, row := range response.Data {
		id, traceID := str(row["id"]), str(row["traceId"])
		if !allowed[traceID] || !taskSpanIDPattern.MatchString(id) {
			return result, fmt.Errorf("invalid Langfuse timeline scope")
		}
		step := taskTraceTimelineStep{Model: str(row["model"]), ID: id, TraceID: traceID, ParentID: str(row["parentObservationId"]), Name: str(row["name"]), Type: str(row["type"]), Level: str(row["level"]), Start: str(row["startTime"]), End: str(row["endTime"])}
		if usage, ok := row["usageDetails"].(map[string]any); ok {
			if n, ok := nonnegativeMetric(usage, "total"); ok {
				step.Tokens = &n
			}
		}
		if step.Tokens == nil {
			if n, ok := nonnegativeMetric(row, "totalTokens"); ok {
				step.Tokens = &n
			}
		}
		result.Steps = append(result.Steps, step)
	}
	return result, nil
}

func (h *ProjectHandler) writeTaskTraceView(ctx context.Context, w http.ResponseWriter, config langfuseQuery, view taskTraceViewRequest, bundle taskTraceBundle, ids []string, visible map[string]map[string]any) {
	switch view.mode {
	case "summary":
		httputil.WriteJSON(w, 200, makeTaskTraceOverview(ctx, config, bundle, ids, visible))
	case "timeline":
		selected := []string{}
		for _, id := range ids {
			if str(visible[id]["userId"]) == view.agent {
				selected = append(selected, id)
			}
		}
		if len(selected) == 0 {
			httputil.WriteError(w, 404, "agent has no visible task traces")
			return
		}
		sort.SliceStable(selected, func(i, j int) bool {
			return str(visible[selected[i]]["timestamp"]) > str(visible[selected[j]]["timestamp"])
		})
		result, err := config.taskTimeline(ctx, view, selected, bundle.QueriedAt)
		if err != nil {
			httputil.WriteError(w, 502, err.Error())
			return
		}
		httputil.WriteJSON(w, 200, result)
	case "span":
		i := sort.SearchStrings(ids, view.traceID)
		if i == len(ids) || ids[i] != view.traceID {
			httputil.WriteError(w, 404, "trace not found")
			return
		}
		var row map[string]any
		if err := config.get(ctx, "observations/"+url.PathEscape(view.spanID), &row); err != nil {
			httputil.WriteError(w, 502, err.Error())
			return
		}
		if str(row["id"]) != view.spanID || str(row["traceId"]) != view.traceID {
			httputil.WriteError(w, 404, "span not found")
			return
		}
		httputil.WriteJSON(w, 200, row)
	}
}
