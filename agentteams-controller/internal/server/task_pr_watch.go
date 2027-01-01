package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Routes are explicit administrator read grants, keyed by team then lowercase
// owner/repo. "*" shares a public repository with all teams. Never accept a
// gateway, tool, token or arbitrary URL from a task or from review text.
var pullURL = regexp.MustCompile(`https://github\.com/([a-zA-Z0-9-]+)/([a-zA-Z0-9_.-]+)/pull/([1-9][0-9]*)\b`)

type prRead func(context.Context, string, string, string, int) (map[string]any, error)

func (h *gatewayAssets) readPR(ctx context.Context, route, owner, repo string, n int) (map[string]any, error) {
	record, err := h.readMCP(ctx, route)
	if err != nil || record == nil || !record.Managed || record.GatewayState != "ready" || record.Probe.Key == "" {
		return nil, fmt.Errorf("MCP unavailable")
	}
	return withManagedMCP(ctx, record, func(client *managedMCPClient) (map[string]any, error) {
		methods := []string{"get", "get_comments", "get_reviews", "get_review_comments", "get_check_runs", "get_status"}
		values := make([]any, len(methods))
		var wg sync.WaitGroup
		for i, method := range methods {
			read := func(c *managedMCPClient) {
				result, err := c.rpc("tools/call", map[string]any{"name": "pull_request_read", "arguments": map[string]any{"owner": owner, "repo": repo, "pullNumber": n, "method": method, "perPage": 100}})
				content, _ := result["content"].([]any)
				var data any
				if err == nil && result["isError"] != true && len(content) == 1 && json.Unmarshal([]byte(textField(object(content[0])["text"])), &data) == nil {
					values[i] = data
				}
			}
			// A single SSE reader must consume responses in order. Streamable HTTP
			// requests share the negotiated session but own their JSON-RPC ids.
			if client.stream != nil {
				read(client)
				continue
			}
			c := *client
			c.id += i
			wg.Add(1)
			go func() { defer wg.Done(); read(&c) }()
		}
		wg.Wait()
		out := map[string]any{}
		for i, key := range methods {
			if values[i] == nil {
				return nil, fmt.Errorf("incomplete PR read: %s", key)
			}
			out[key] = values[i]
		}
		return out, nil
	})
}

// A due Leader observation gets one consistent comparison against the previous
// successful round. Never turn a failed or truncated read into "unchanged".
func (h *TaskHandler) observePRs(parent context.Context, team string, watch map[string]any, delivery string) {
	prev := coordinationMap(watch, "pullRequests")
	delete(watch, "pullRequests")
	if h.prRead == nil {
		return
	}
	var routes map[string]map[string]string
	if json.Unmarshal([]byte(os.Getenv("AGENTTEAMS_PR_WATCH_ROUTES")), &routes) != nil {
		return
	}
	targets := map[string][]string{}
	for _, m := range pullURL.FindAllStringSubmatch(coordinationString(watch, "goal"), -1) {
		targets[m[0]] = m
	}
	if len(targets) == 0 || len(targets) > 6 {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 14*time.Second)
	defer cancel()
	snapshot := map[string]any{"delivery": delivery, "complete": false}
	watch["pullRequests"] = snapshot
	var mu sync.Mutex
	var wg sync.WaitGroup
	results := map[string]map[string]any{}
	for url, m := range targets {
		name := strings.ToLower(m[1] + "/" + m[2])
		route, ok := routes[team][name]
		if !ok {
			route = routes["*"][name]
		}
		n, err := strconv.Atoi(m[3])
		if route == "" || err != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := h.prRead(ctx, route, m[1], m[2], n)
			if err == nil {
				mu.Lock()
				results[url] = v
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(results) != len(targets) {
		return
	}
	items := map[string]any{}
	for url, r := range results {
		item, ok := compactPR(r)
		if !ok {
			return
		}
		items[url] = item
	}
	encoded, _ := json.Marshal(items)
	digest := fmt.Sprintf("%x", sha256.Sum256(encoded))
	snapshot["complete"], snapshot["items"], snapshot["digest"] = true, items, digest
	snapshot["unchanged"] = prev["complete"] == true && prev["digest"] == digest
	if snapshot["unchanged"] == true && validPRReport(coordinationString(prev, "report")) {
		snapshot["report"] = prev["report"]
		snapshot["reviewedSteps"] = prev["reviewedSteps"]
	}
}

func compactPR(r map[string]any) (map[string]any, bool) {
	pr := object(r["get"])
	head := textField(object(pr["head"])["sha"])
	if head == "" || textField(pr["state"]) == "" {
		return nil, false
	}
	item := map[string]any{"head": head, "state": pr["state"], "merged": pr["merged"], "draft": pr["draft"], "conflict": pr["mergeable_state"] == "dirty", "base": object(pr["base"])["sha"]}
	for _, key := range []string{"get_comments", "get_reviews", "get_review_comments", "get_check_runs", "get_status"} {
		data := object(r[key])
		rows, ok := r[key].([]any)
		switch key {
		case "get_review_comments":
			rows, ok = data["review_threads"].([]any)
			if object(data["pageInfo"])["hasNextPage"] != false {
				return nil, false
			}
		case "get_check_runs", "get_status":
			field := "check_runs"
			if key == "get_status" {
				field = "statuses"
				if data["sha"] != head {
					return nil, false
				}
			}
			rows, ok = data[field].([]any)
			if data["total_count"] != float64(len(rows)) {
				return nil, false
			}
		default:
			if len(rows) >= 100 {
				return nil, false
			}
		}
		if !ok {
			return nil, false
		}
		entries := []any{}
		for _, row := range rows {
			obj := object(row)
			if obj == nil {
				return nil, false
			}
			if key == "get_check_runs" || key == "get_status" {
				state := textField(obj["conclusion"])
				if key == "get_status" {
					state = textField(obj["state"])
				}
				if state == "" || state == "pending" {
					item["pending"] = true
					continue
				}
				switch state {
				case "neutral", "success", "skipped":
					continue
				}
				entries = append(entries, map[string]any{"name": obj["name"], "context": obj["context"], "state": state, "id": obj["id"]})
				continue
			}
			if key == "get_review_comments" && (obj["isResolved"] == true || obj["is_resolved"] == true) {
				continue
			}
			body := []rune(textField(obj["body"]))
			raw, _ := json.Marshal(row)
			entries = append(entries, map[string]any{"id": obj["id"], "state": obj["state"], "url": obj["html_url"], "updated": obj["updated_at"], "preview": string(body[:min(len(body), 320)]), "digest": fmt.Sprintf("%x", sha256.Sum256(raw))})
		}
		if len(entries) > 10 {
			raw, _ := json.Marshal(entries)
			item[key+"Digest"] = fmt.Sprintf("%x", sha256.Sum256(raw))
			entries = entries[len(entries)-10:]
		}
		item[key] = entries
	}
	return item, true
}

// A snapshot comparison alone cannot establish that comments were handled.
// Only the owning Leader can acknowledge that nothing remains except waiting
// for external changes. The receipt lives with this exact PR and plan snapshot.
func validPRReport(report string) bool {
	return report == "zh" || report == "en" || report == "quiet"
}

func prPlanDigest(task map[string]any) string {
	b, _ := json.Marshal(persistSteps(task))
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func currentPRSnapshot(task map[string]any, delivery string) map[string]any {
	w := coordinationMap(task, "persist")
	s := coordinationMap(w, "pullRequests")
	if delivery == "" || w["delivery"] != delivery || s["delivery"] != delivery || w["mode"] != "follow_up" ||
		!persistRunnable(task) || !coordinationReady(task) || w["state"] != "checking" ||
		s["complete"] != true || !validArtifactDigest(coordinationString(s, "digest")) ||
		s["steps"] != prPlanDigest(task) || len(coordinationMap(s, "items")) == 0 ||
		coordinationMap(coordinationMap(task, "task_notifications"), "ready")["status"] == "failed" {
		return nil
	}
	return s
}

func acknowledgePRWatch(task map[string]any, delivery, report string) bool {
	s := currentPRSnapshot(task, delivery)
	if s == nil || !validPRReport(report) {
		return false
	}
	s["report"], s["reviewedSteps"] = report, s["steps"]
	return true
}

func prWaitNotice(task map[string]any, delivery string) (string, bool) {
	s := currentPRSnapshot(task, delivery)
	if s["unchanged"] != true || s["reviewedSteps"] != s["steps"] {
		return "", false
	}
	switch s["report"] {
	case "zh":
		return "PR 状态无更新，下一轮继续。", true
	case "en":
		return "No PR updates. I’ll check again next round.", true
	case "quiet":
		return "", true
	}
	return "", false
}
