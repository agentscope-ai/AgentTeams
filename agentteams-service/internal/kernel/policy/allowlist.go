package policy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// Allowlist evaluates config.policy kind=allowlist rows:
//
//	{"assignee_ids": ["w1"], "team_ids": ["team-a"]}
//
// Project scope ("project:<uid>") overrides global. An empty definition (no
// assignee_ids and no team_ids) counts as "not configured".
type Allowlist struct {
	DB *sql.DB
}

type allowlistDefinition struct {
	AssigneeIDs []string `json:"assignee_ids"`
	TeamIDs     []string `json:"team_ids"`
}

func parseAllowlist(def []byte) (allowlistDefinition, bool) {
	var d allowlistDefinition
	if err := json.Unmarshal(def, &d); err != nil {
		return d, false
	}
	if len(d.AssigneeIDs) == 0 && len(d.TeamIDs) == 0 {
		return d, false
	}
	return d, true
}

func contains(list []string, value string) bool {
	for _, v := range list {
		if strings.TrimSpace(v) == value {
			return true
		}
	}
	return false
}

// TaskAllowed reports whether the team/assignee pair is allowlisted.
func (a *Allowlist) TaskAllowed(ctx context.Context, projectUID, teamID, assigneeID string) (bool, bool, error) {
	if a == nil || a.DB == nil {
		return false, false, nil
	}
	projectScope := "project:" + projectUID
	rows, err := a.DB.QueryContext(ctx,
		"SELECT scope, definition_json FROM policies WHERE kind = 'allowlist' AND scope IN (?, 'global')",
		projectScope)
	if err != nil {
		return false, false, fmt.Errorf("policy: allowlist lookup: %w", err)
	}
	defer rows.Close()
	var projectDef, globalDef allowlistDefinition
	var hasProject, hasGlobal bool
	for rows.Next() {
		var scope string
		var def []byte
		if err := rows.Scan(&scope, &def); err != nil {
			return false, false, err
		}
		parsed, ok := parseAllowlist(def)
		if !ok {
			continue
		}
		if scope == projectScope {
			projectDef, hasProject = parsed, true
		} else {
			globalDef, hasGlobal = parsed, true
		}
	}
	if err := rows.Err(); err != nil {
		return false, false, err
	}
	def := globalDef
	configured := hasGlobal
	if hasProject {
		def, configured = projectDef, true
	}
	if !configured {
		return false, false, nil
	}
	if len(def.TeamIDs) > 0 && !contains(def.TeamIDs, teamID) {
		return false, true, nil
	}
	if len(def.AssigneeIDs) > 0 && !contains(def.AssigneeIDs, assigneeID) {
		return false, true, nil
	}
	return true, true, nil
}
