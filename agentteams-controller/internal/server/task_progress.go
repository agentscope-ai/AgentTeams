package server

import (
	"encoding/json"
	"maps"
)

// Groups are optional presentation metadata keyed by stable plan step IDs.
// Execution IDs, dependency edges, approvals and monitoring stay authoritative.
type taskProgressGroup struct {
	Title  string   `json:"title"`
	Steps  []string `json:"steps"`
	Status string   `json:"status"`
}

func progressGroups(task map[string]any) []taskProgressGroup {
	raw := task["task_progress_groups"]
	if raw == nil {
		return nil
	}
	var groups []taskProgressGroup
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, &groups) != nil || len(groups) == 0 {
		return nil
	}
	nodes, _ := task["tasks"].([]any)
	byID := map[string]map[string]any{}
	for _, item := range nodes {
		n, _ := item.(map[string]any)
		id := coordinationString(n, "step_id")
		if id == "" || byID[id] != nil {
			return nil
		}
		byID[id] = n
	}
	priority := map[string]int{"completed": 0, "planned": 1, "assigned": 2, "in_progress": 3, "submitted": 4, "blocked": 6}
	for i, g := range groups {
		if g.Title == "" || len(g.Steps) == 0 {
			return nil
		}
		best := -1
		for _, id := range g.Steps {
			n := byID[id]
			if n == nil {
				return nil
			}
			delete(byID, id)
			status := coordinationString(n, "status")
			rank, ok := priority[status]
			if !ok {
				rank = 5
			}
			if rank > best {
				groups[i].Status = status
				best = rank
			}
		}
	}
	// Never hide work added after a group layout was saved.
	for _, item := range nodes {
		n := item.(map[string]any)
		id := coordinationString(n, "step_id")
		if byID[id] != nil {
			groups = append(groups, taskProgressGroup{coordinationString(n, "title"), []string{id}, coordinationString(n, "status")})
		}
	}
	return groups
}

func progressWatch(watch map[string]any, groups []taskProgressGroup) map[string]any {
	if len(groups) == 0 || watch == nil {
		return watch
	}
	out := maps.Clone(watch)
	details := maps.Clone(coordinationMap(watch, "details"))
	if details == nil {
		details = map[string]any{}
	}
	done := 0
	for _, g := range groups {
		if g.Status == "completed" {
			done++
		}
	}
	details["groupDone"], details["groupTotal"] = done, len(groups)
	out["details"] = details
	return out
}
