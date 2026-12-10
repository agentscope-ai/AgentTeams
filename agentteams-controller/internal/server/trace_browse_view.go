package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"golang.org/x/sync/errgroup"
)

const traceMetricsBatchSize = 12

func traceMetricsFilter(ids []string) map[string]any {
	return map[string]any{"column": "traceId", "type": "stringOptions", "operator": "any of", "value": ids}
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

func (config langfuseQuery) traceBrowseMetrics(ctx context.Context, ids []string, from, to string) ([]map[string]any, error) {
	batches := make([][]map[string]any, (len(ids)+traceMetricsBatchSize-1)/traceMetricsBatchSize)
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	for start := 0; start < len(ids); start += traceMetricsBatchSize {
		i, batch := start/traceMetricsBatchSize, ids[start:min(start+traceMetricsBatchSize, len(ids))]
		group.Go(func() error {
			query := map[string]any{"view": "observations", "dimensions": []map[string]string{{"field": "traceId"}, {"field": "type"}, {"field": "level"}},
				"metrics": []map[string]string{{"measure": "count", "aggregation": "count"}, {"measure": "totalTokens", "aggregation": "sum"}, {"measure": "totalTokens", "aggregation": "min"}},
				"filters": []map[string]any{traceMetricsFilter(batch)}, "fromTimestamp": from, "toTimestamp": to}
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
	rows, err := config.traceBrowseMetrics(ctx, ids, from.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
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
	for start := 0; start < len(ids) && ctx.Err() == nil; start += traceMetricsBatchSize {
		batch := ids[start:min(start+traceMetricsBatchSize, len(ids))]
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
			"filters":       []map[string]any{traceMetricsFilter(batch), {"column": "name", "type": "stringOptions", "operator": "any of", "value": names}},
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

type traceBrowseStep struct {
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

const traceBrowsePageSize = 25

var traceBrowseSpanID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type traceBrowsePage struct {
	Page       int               `json:"page"`
	TotalPages int               `json:"total_pages"`
	Steps      []traceBrowseStep `json:"steps"`
}

func (config langfuseQuery) tracePage(ctx context.Context, id string, page int, cutoff time.Time, infrastructure bool) (traceBrowsePage, error) {
	result := traceBrowsePage{Page: page, Steps: []traceBrowseStep{}}
	filters := []map[string]any{traceMetricsFilter([]string{id})}
	if !infrastructure {
		filters = append(filters, map[string]any{"type": "string", "column": "name", "operator": "does not contain", "value": "http.request"})
	}
	raw, _ := json.Marshal(filters)
	query := url.Values{"filter": {string(raw)}, "page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(traceBrowsePageSize)}, "toStartTime": {cutoff.Format(time.RFC3339Nano)}}
	var response struct {
		Data []map[string]any `json:"data"`
		Meta struct {
			TotalPages *int `json:"totalPages"`
		} `json:"meta"`
	}
	if err := config.get(ctx, "observations?"+query.Encode(), &response); err != nil {
		return result, err
	}
	if response.Meta.TotalPages == nil || *response.Meta.TotalPages < 0 || len(response.Data) > traceBrowsePageSize {
		return result, fmt.Errorf("invalid Langfuse timeline page")
	}
	result.TotalPages = *response.Meta.TotalPages
	for _, row := range response.Data {
		span := str(row["id"])
		if str(row["traceId"]) != id || !traceBrowseSpanID.MatchString(span) {
			return result, fmt.Errorf("invalid Langfuse timeline scope")
		}
		step := traceBrowseStep{ID: span, TraceID: id, Name: str(row["name"]), Type: str(row["type"]), ParentID: str(row["parentObservationId"]), Model: str(row["model"]), Level: str(row["level"]), Start: str(row["startTime"]), End: str(row["endTime"])}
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
	page := 1
	cutoff := time.Now().UTC()
	if mode != "span" && mode != "timeline" {
		httputil.WriteError(w, 400, "invalid trace view")
		return
	}
	span := q.Get("span_id")
	if mode == "span" && !traceBrowseSpanID.MatchString(span) {
		httputil.WriteError(w, 400, "invalid span id")
		return
	}
	if raw := q.Get("page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 10000 {
			httputil.WriteError(w, 400, "invalid page")
			return
		}
		page = n
	}
	if raw := q.Get("as_of"); raw != "" {
		value, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil || value.After(cutoff) {
			httputil.WriteError(w, 400, "invalid snapshot timestamp")
			return
		}
		cutoff = value.UTC()
	}
	infrastructure := q.Get("infrastructure")
	if infrastructure != "" && infrastructure != "true" && infrastructure != "false" {
		httputil.WriteError(w, 400, "invalid infrastructure flag")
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
		var row map[string]any
		if err := config.get(ctx, "observations/"+url.PathEscape(span), &row); err != nil {
			httputil.WriteError(w, 502, err.Error())
			return
		}
		if str(row["id"]) != span || str(row["traceId"]) != id {
			httputil.WriteError(w, 404, "span not found")
			return
		}
		httputil.WriteJSON(w, 200, row)
		return
	}
	result, err := config.tracePage(ctx, id, page, cutoff, infrastructure == "true")
	if err != nil {
		httputil.WriteError(w, 502, err.Error())
		return
	}
	item := map[string]any{}
	for _, k := range []string{"id", "timestamp", "userId", "name", "sessionId", "tags"} {
		item[k] = header.Data[0][k]
	}
	item["upstreamTraceId"] = traceField(header.Data[0], "agentteams.upstream.trace_id")
	httputil.WriteJSON(w, 200, map[string]any{"trace": item, "page": result, "as_of": cutoff.Format(time.RFC3339Nano)})
}
