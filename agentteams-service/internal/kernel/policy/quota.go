package policy

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// Quota enforces config.policy kind=quota: { "max_tasks": N }.
// Project scope ("project:<uid>") overrides the global scope.
type Quota struct {
	DB *sql.DB
}

type quotaDefinition struct {
	MaxTasks int `json:"max_tasks"`
}

// ExtractMaxTasks parses the quota definition.
func ExtractMaxTasks(def []byte) (int, bool) {
	var d quotaDefinition
	if err := json.Unmarshal(def, &d); err != nil || d.MaxTasks <= 0 {
		return 0, false
	}
	return d.MaxTasks, true
}

// QuotaFor returns the effective max task count for the project.
func (q *Quota) QuotaFor(ctx context.Context, projectUID string) (int, bool, error) {
	if q == nil || q.DB == nil {
		return 0, false, nil
	}
	projectScope := "project:" + projectUID
	rows, err := q.DB.QueryContext(ctx,
		"SELECT scope, definition_json FROM policies WHERE kind = 'quota' AND scope IN (?, 'global')",
		projectScope)
	if err != nil {
		return 0, false, fmt.Errorf("policy: quota lookup: %w", err)
	}
	defer rows.Close()
	var projectMax, globalMax int
	var haveProject, haveGlobal bool
	for rows.Next() {
		var scope string
		var def []byte
		if err := rows.Scan(&scope, &def); err != nil {
			return 0, false, err
		}
		max, ok := ExtractMaxTasks(def)
		if !ok {
			continue
		}
		if scope == projectScope {
			projectMax, haveProject = max, true
		} else {
			globalMax, haveGlobal = max, true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	if haveProject {
		return projectMax, true, nil
	}
	if haveGlobal {
		return globalMax, true, nil
	}
	return 0, false, nil
}
