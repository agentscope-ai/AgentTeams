package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

type roomTokens struct {
	Input   int64            `json:"input"`
	Output  int64            `json:"output"`
	Cached  int64            `json:"cached"`
	Turns   int64            `json:"turns"`
	Updated int64            `json:"updated"`
	Workers map[string]int64 `json:"workers,omitempty"`
}

var usageWorkerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,252}$`)

// Ignore an inconsistent optional breakdown without discarding the room totals.
func (u *roomTokens) validateWorkers() {
	remaining := u.Input + u.Output
	for name, count := range u.Workers {
		if !usageWorkerName.MatchString(name) || count <= 0 || count > remaining {
			u.Workers = nil
			return
		}
		remaining -= count
	}
}

func (h *chatContextHandler) roomUsage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	caller := auth.CallerFromContext(r.Context())
	bearer := requestBearerToken(r)
	room := r.URL.Query().Get("room_id")
	if caller == nil || caller.MatrixUserID == "" || bearer == "" || caller.IsWorkerScoped() || (caller.Role != auth.RoleHuman && caller.Role != auth.RoleAdmin) || h.members == nil {
		httputil.WriteError(w, 403, "Matrix user required")
		return
	}
	if !strings.HasPrefix(room, "!") || len(room) > 255 || strings.ContainsAny(room, " /\\\r\n\t") {
		httputil.WriteError(w, 400, "invalid room")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	members, err := h.members(ctx, room, bearer)
	joined := false
	for _, m := range members {
		if m.Membership == "join" && m.UserID == caller.MatrixUserID {
			joined = true
			break
		}
	}
	if err != nil || !joined {
		httputil.WriteError(w, 403, "joined room required")
		return
	}
	if h.usageSource != nil {
		config, err := h.usageSource(ctx)
		if err != nil {
			httputil.WriteError(w, 503, "usage configuration unavailable")
			return
		}
		if config.LangfuseURL != "" {
			queryCtx, done := context.WithTimeout(r.Context(), 15*time.Second)
			defer done()
			usage, err := config.roomTokens(queryCtx, room)
			if err != nil {
				httputil.WriteError(w, 502, "Langfuse usage query failed")
				return
			}
			if usage.Turns == 0 {
				httputil.WriteError(w, 404, "usage unavailable")
				return
			}
			httputil.WriteJSON(w, 200, usage)
			return
		}
	}
	// Local Docker installations without a configured tracing backend.
	key := sha256.Sum256([]byte(room))
	data, err := os.ReadFile(filepath.Join("/run/agentteams-usage", hex.EncodeToString(key[:])+".json"))
	var u roomTokens
	if err != nil || json.Unmarshal(data, &u) != nil || u.Input < 0 || u.Output < 0 || u.Input > 1<<60 || u.Output > 1<<60 || u.Cached < 0 || u.Cached > u.Input || u.Turns < 1 || u.Updated < 1 {
		httputil.WriteError(w, 404, "usage unavailable")
		return
	}
	u.validateWorkers()
	httputil.WriteJSON(w, 200, u)
}

func (h *TaskHandler) roomUsageSource(ctx context.Context) (langfuseQuery, error) {
	if h.configReader == nil {
		return langfuseQuery{}, nil
	}
	cfg, _, err := h.readObservabilityConfig(ctx)
	if err != nil || cfg["enabled"] != true || cfg["backend"] != "langfuse" {
		return langfuseQuery{}, err
	}
	return queryFromConfig(cfg)
}

func (config langfuseQuery) roomTokens(ctx context.Context, room string) (roomTokens, error) {
	u := roomTokens{Workers: map[string]int64{}}
	traces, err := config.readPages(ctx, "traces", url.Values{"tags": {"room:" + room}, "fields": {"core"}, "toTimestamp": {time.Now().UTC().Format(time.RFC3339Nano)}})
	if err != nil {
		return u, err
	}
	workers := map[string]string{}
	var ids []string
	for _, row := range traces {
		id := str(row["id"])
		if id == "" || traceIdentity(row, "room") != room {
			return u, fmt.Errorf("unexpected room trace")
		}
		if _, seen := workers[id]; seen {
			continue
		}
		workers[id] = str(row["userId"])
		ids = append(ids, id)
	}
	observations, err := config.observationPages(ctx, ids, []string{"GENERATION", "AGENT"})
	if err != nil {
		return u, err
	}
	for id, rows := range observations {
		// Some harnesses report only a turn total. Prefer measured model calls
		// when the same trace also includes an agent-level rollup.
		var calls, agent roomTokens
		seen := map[string]bool{}
		for _, row := range rows {
			oid := str(row["id"])
			if oid == "" || seen[oid] {
				continue
			}
			seen[oid] = true
			dest := &calls
			if row["type"] == "AGENT" {
				dest = &agent
			} else if row["type"] != "GENERATION" {
				continue
			}
			usage, _ := row["usageDetails"].(map[string]any)
			total, ok := nonnegativeMetric(usage, "total")
			if !ok || total == 0 {
				continue
			}
			output, _ := nonnegativeMetric(usage, "output")
			cached, _ := nonnegativeMetric(usage, "input_cached_tokens")
			stamp, err := time.Parse(time.RFC3339Nano, str(row["startTime"]))
			if err != nil || output > total || cached > total-output {
				return u, fmt.Errorf("invalid observation usage")
			}
			dest.Input += total - output
			dest.Output += output
			dest.Cached += cached
			dest.Updated = max(dest.Updated, stamp.Unix())
		}
		if calls.Updated == 0 {
			calls = agent
		}
		if calls.Updated == 0 {
			continue
		}
		u.Turns++
		u.Input += calls.Input
		u.Output += calls.Output
		u.Cached += calls.Cached
		u.Updated = max(u.Updated, calls.Updated)
		if name := workers[id]; usageWorkerName.MatchString(name) {
			u.Workers[name] += calls.Input + calls.Output
		}
	}
	return u, nil
}
