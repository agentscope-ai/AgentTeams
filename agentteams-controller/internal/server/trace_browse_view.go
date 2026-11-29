package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

type traceListStats struct {
	ModelCalls   int64  `json:"modelCalls"`
	FailedModels int64  `json:"failedModels"`
	ToolCalls    int64  `json:"toolCalls"`
	FailedTools  int64  `json:"failedTools"`
	Tokens       *int64 `json:"tokens"`
	TokenPartial bool   `json:"tokenPartial"`
}

func (config langfuseQuery) addTraceListStats(ctx context.Context, items []map[string]any) {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	now := time.Now().UTC()
	from := now
	ids := []string{}
	byID := map[string]map[string]any{}
	for _, item := range items {
		if id := str(item["id"]); traceIDPattern.MatchString(id) {
			ids = append(ids, id)
			byID[id] = item
			if at, err := time.Parse(time.RFC3339Nano, str(item["timestamp"])); err == nil && at.Before(from) {
				from = at
			}
		}
	}
	from = from.Add(-24 * time.Hour)
	rows, err := config.taskOverviewMetrics(ctx, ids, from.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err != nil {
		return
	}
	stats := map[string]*traceListStats{}
	for _, row := range rows {
		id := str(row["traceId"])
		if stats[id] == nil {
			stats[id] = &traceListStats{}
		}
		out := stats[id]
		n, _ := nonnegativeMetric(row, "count_count")
		failed := str(row["level"]) == "ERROR"
		switch str(row["type"]) {
		case "GENERATION":
			out.ModelCalls += n
			if failed {
				out.FailedModels += n
			}
			if tokens, ok := nonnegativeMetric(row, "sum_totalTokens"); ok && tokens > 0 {
				if out.Tokens == nil {
					out.Tokens = new(int64)
				}
				*out.Tokens += tokens
			}
			// V1 represents absent usage as zero. Be conservative with mixed
			// zero/nonzero groups rather than declaring a complete total.
			minTokens, known := nonnegativeMetric(row, "min_totalTokens")
			out.TokenPartial = out.TokenPartial || !known || minTokens == 0
		case "TOOL":
			out.ToolCalls += n
			if failed {
				out.FailedTools += n
			}
		}
	}
	for _, item := range items {
		if out := stats[str(item["id"])]; out != nil {
			item["stats"] = out
		}
	}
	// The exported trace name normally matches the root name (including native
	// runtimes). Only report an end when that exact name identifies one span.
	for start := 0; start < len(ids) && ctx.Err() == nil; start += taskTraceMetricsBatchSize {
		batch := ids[start:min(start+taskTraceMetricsBatchSize, len(ids))]
		allowed := map[string]string{}
		names := []string{}
		for _, id := range batch {
			if name := str(byID[id]["name"]); name != "" {
				allowed[id] = name
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			continue
		}
		query := map[string]any{"view": "observations", "dimensions": []map[string]string{{"field": "traceId"}, {"field": "name"}},
			"metrics":       []map[string]string{{"measure": "count", "aggregation": "count"}, {"measure": "latency", "aggregation": "max"}},
			"filters":       []map[string]any{taskTraceMetricsFilter(batch), {"column": "name", "type": "stringOptions", "operator": "any of", "value": names}},
			"fromTimestamp": from.Format(time.RFC3339Nano), "toTimestamp": now.Format(time.RFC3339Nano)}
		payload, _ := json.Marshal(query)
		var out struct {
			Data []map[string]any `json:"data"`
		}
		if config.get(ctx, "metrics?"+url.Values{"query": {string(payload)}}.Encode(), &out) != nil {
			continue
		}
		for _, row := range out.Data {
			id := str(row["traceId"])
			if allowed[id] == "" || allowed[id] != str(row["name"]) {
				continue
			}
			if n, _ := nonnegativeMetric(row, "count_count"); n != 1 {
				continue
			}
			ms, ok := nonnegativeMetric(row, "max_latency")
			if !ok || ms == 0 || ms > maxTraceDurationMillis {
				continue
			}
			if at, err := time.Parse(time.RFC3339Nano, str(byID[id]["timestamp"])); err == nil {
				byID[id]["endTime"] = at.Add(time.Duration(ms) * time.Millisecond).Format(time.RFC3339Nano)
			}
		}
	}
}

const maxTraceDurationMillis = int64(365 * 24 * 60 * 60 * 1000)

func traceExactIDFilter(id string) map[string]any {
	return map[string]any{"column": "id", "type": "string", "operator": "=", "value": id}
}

func (h *ProjectHandler) getTraceBrowseView(w http.ResponseWriter, r *http.Request, id string) {
	caller := traceReader(w, r)
	if caller == nil {
		return
	}
	if !traceIDPattern.MatchString(id) {
		httputil.WriteError(w, 400, "invalid trace id")
		return
	}
	q := r.URL.Query()
	mode := q.Get("view")
	var view taskTraceViewRequest
	if mode == "timeline" {
		q.Set("agent", "single-trace")
	}
	if mode == "span" {
		q.Set("trace_id", id)
	}
	var err error
	view, err = parseTaskTraceView(q)
	if err != nil || (mode != "timeline" && mode != "span") {
		httputil.WriteError(w, 400, "invalid trace view")
		return
	}
	workers, err := h.traceWorkers(r.Context(), caller)
	if err != nil {
		httputil.WriteError(w, 503, "cannot verify trace resource scope")
		return
	}
	if len(workers) == 0 {
		httputil.WriteError(w, 404, "trace not found")
		return
	}
	config, err := h.langfuseConfiguration(r.Context())
	if err != nil {
		httputil.WriteError(w, 503, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	// List filtering by ID avoids the legacy trace-by-ID endpoint which
	// embeds observation content in its default response.
	filter := []map[string]any{}
	_ = json.Unmarshal([]byte(traceWorkerFilter(workers, url.Values{"tags": {"agentteams", "worker-turn"}})), &filter)
	filter = append(filter, traceExactIDFilter(id))
	encoded, _ := json.Marshal(filter)
	var header struct {
		Data []map[string]any `json:"data"`
	}
	err = config.get(ctx, "traces?"+url.Values{"filter": {string(encoded)}, "fields": {"core,io"}, "limit": {"1"}}.Encode(), &header)
	if err != nil {
		httputil.WriteError(w, 502, err.Error())
		return
	}
	if len(header.Data) != 1 || str(header.Data[0]["id"]) != id || !traceIsVisible(header.Data[0], workers) {
		httputil.WriteError(w, 404, "trace not found or not authorized")
		return
	}
	if mode == "span" {
		h.writeTaskTraceView(ctx, w, config, view, taskTraceBundle{}, []string{id}, nil)
		return
	}
	cutoff := view.asOf
	if cutoff.IsZero() {
		cutoff = time.Now().UTC()
	}
	view.agent = str(header.Data[0]["userId"])
	page, err := config.taskTimeline(ctx, view, []string{id}, cutoff.Format(time.RFC3339Nano))
	if err != nil {
		httputil.WriteError(w, 502, err.Error())
		return
	}
	item := map[string]any{}
	for _, k := range []string{"id", "timestamp", "userId", "name", "sessionId", "tags"} {
		item[k] = header.Data[0][k]
	}
	item["upstreamTraceId"] = traceField(header.Data[0], "agentteams.upstream.trace_id")
	httputil.WriteJSON(w, 200, map[string]any{"trace": item, "page": page, "as_of": cutoff.Format(time.RFC3339Nano)})
}
