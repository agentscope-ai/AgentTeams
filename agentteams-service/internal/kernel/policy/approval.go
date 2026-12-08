package policy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

// Approval evaluates config.policy kind=approval rows:
//
//	{"action": "accept"|"restore"|"*", "require_approval": bool,
//	 "required_role": "human"|"manager"|..., "quorum": 1, "ttl_seconds": 86400}
//
// Project scope ("project:<uid>") overrides global; a rule for the exact
// action overrides the "*" catch-all.
type Approval struct {
	DB *sql.DB
}

type approvalDefinition struct {
	Action          string `json:"action"`
	RequireApproval *bool  `json:"require_approval"`
	RequiredRole    string `json:"required_role"`
	Quorum          int    `json:"quorum"`
	TTLSeconds      int    `json:"ttl_seconds"`
}

// parseApprovalDefinition converts one row into the action matcher.
func parseApprovalDefinition(def []byte) (approvalDefinition, bool) {
	var d approvalDefinition
	if err := json.Unmarshal(def, &d); err != nil {
		return d, false
	}
	d.Action = strings.TrimSpace(d.Action)
	if d.Action == "" {
		d.Action = "*"
	}
	return d, true
}

func (d approvalDefinition) matches(action string) bool {
	return d.Action == "*" || d.Action == action
}

// ApprovalRuleFor returns the effective rule for the project/action.
func (a *Approval) ApprovalRuleFor(ctx context.Context, projectUID, action string) (task.ApprovalRule, bool, error) {
	if a == nil || a.DB == nil {
		return task.ApprovalRule{}, false, nil
	}
	projectScope := "project:" + projectUID
	rows, err := a.DB.QueryContext(ctx,
		"SELECT scope, definition_json FROM policies WHERE kind = 'approval' AND scope IN (?, 'global')",
		projectScope)
	if err != nil {
		return task.ApprovalRule{}, false, fmt.Errorf("policy: approval lookup: %w", err)
	}
	defer rows.Close()
	type candidate struct {
		def approvalDefinition
	}
	var bestScope string
	var best *candidate
	for rows.Next() {
		var scope string
		var def []byte
		if err := rows.Scan(&scope, &def); err != nil {
			return task.ApprovalRule{}, false, err
		}
		parsed, ok := parseApprovalDefinition(def)
		if !ok || !parsed.matches(action) {
			continue
		}
		// project scope beats global; exact action beats "*".
		better := best == nil
		if best != nil {
			scopeRank := func(s string) int {
				if s == projectScope {
					return 2
				}
				return 1
			}
			if scopeRank(scope) > scopeRank(bestScope) {
				better = true
			} else if scopeRank(scope) == scopeRank(bestScope) && parsed.Action == action && best.def.Action == "*" {
				better = true
			}
		}
		if better {
			bestScope = scope
			best = &candidate{def: parsed}
		}
	}
	if err := rows.Err(); err != nil {
		return task.ApprovalRule{}, false, err
	}
	if best == nil {
		return task.ApprovalRule{}, false, nil
	}
	require := best.def.RequireApproval == nil || *best.def.RequireApproval
	rule := task.ApprovalRule{
		RequireApproval: require,
		Policy: task.ApprovalPolicy{
			RequiredRole: best.def.RequiredRole,
			Quorum:       best.def.Quorum,
			TTL:          time.Duration(best.def.TTLSeconds) * time.Second,
		},
	}
	return rule, true, nil
}
