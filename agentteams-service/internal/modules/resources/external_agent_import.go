package resources

// Offline import of ExternalAgent CRs into res.external_agents (R3).
//
// The importer is additive and idempotent: an EA already present with the
// same persisted fields is "unchanged"; a changed one is updated; a missing
// one is created. It never deletes rows and never touches CRs. The CR name is
// preserved (so existing work.tasks assignee_id links keep resolving) and the
// service assigns agent_uid for new rows; binding token hash, bound/expiry
// timestamps, rooms, join codes (hashes) and the team pointer are copied
// verbatim so a bt- binding keeps working across the cutover. No owner Human
// is fabricated: an assistant's ownerHuman is copied as-is and only reported
// as missing when absent from res.humans.
//
// Callers run a dry-run first (apply=false): the result then reports the
// planned action, changed field paths and roster work without writing.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ExternalAgentImportItem is the per-agent outcome reported by
// ImportExternalAgents (also serialized by agentteams-ea-import).
type ExternalAgentImportItem struct {
	Name             string `json:"name"`
	Action           string `json:"action"` // create | update | unchanged | error
	AgentUID         string `json:"agentUid,omitempty"`
	Role             string `json:"role,omitempty"`
	OwnerHuman       string `json:"ownerHuman,omitempty"`
	Team             string `json:"team,omitempty"`
	Status           string `json:"status,omitempty"`
	Bound            bool   `json:"bound"`
	BindingPreserved bool   `json:"bindingPreserved"`
	JoinCodes        int    `json:"joinCodes"`
	// Roster is the worker team-roster action: existing | will_add | added |
	// add_failed | team_missing | not_worker.
	Roster string `json:"roster,omitempty"`
	// OwnerMissing is advisory only: the assistant's ownerHuman is preserved
	// verbatim but not present in res.humans yet.
	OwnerMissing bool     `json:"ownerMissing,omitempty"`
	Changed      []string `json:"changed,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// ExternalAgentImportResult is the batch outcome.
type ExternalAgentImportResult struct {
	Applied   bool                      `json:"applied"`
	Created   int                       `json:"created"`
	Updated   int                       `json:"updated"`
	Unchanged int                       `json:"unchanged"`
	Errors    int                       `json:"errors"`
	Items     []ExternalAgentImportItem `json:"items"`
}

// ImportExternalAgents upserts ExternalAgent documents. apply=false is a
// dry-run: it reads the DB to classify each item but performs no writes.
func (s *SQLStore) ImportExternalAgents(ctx context.Context, docs []json.RawMessage, apply bool) (ExternalAgentImportResult, error) {
	result := ExternalAgentImportResult{Applied: apply, Items: []ExternalAgentImportItem{}}
	if len(docs) == 0 {
		return result, nil
	}
	recs := make(map[string]*ExternalAgentRecord, len(docs))
	order := make([]string, 0, len(docs))
	for i, raw := range docs {
		rec, err := RecordFromDocument(raw, "")
		if err != nil {
			result.Items = append(result.Items, ExternalAgentImportItem{
				Name:   fmt.Sprintf("item-%d", i),
				Action: "error",
				Error:  err.Error(),
			})
			result.Errors++
			continue
		}
		if _, dup := recs[rec.Name]; dup {
			result.Items = append(result.Items, ExternalAgentImportItem{
				Name:   rec.Name,
				Action: "error",
				Error:  "duplicate ExternalAgent name in the import batch",
			})
			result.Errors++
			continue
		}
		recs[rec.Name] = rec
		order = append(order, rec.Name)
	}
	sort.Strings(order)

	for _, name := range order {
		rec := recs[name]
		item := ExternalAgentImportItem{
			Name:             name,
			Role:             rec.Role,
			OwnerHuman:       rec.OwnerHuman,
			Team:             rec.TeamKey,
			Status:           rec.Status,
			Bound:            rec.Status == ExternalAgentStatusBound && rec.BindingTokenHash != "",
			BindingPreserved: rec.BindingTokenHash != "",
			JoinCodes:        len(rec.JoinCodes),
		}
		existing, err := s.GetExternalAgent(ctx, name)
		switch {
		case err == nil:
			item.AgentUID = existing.AgentUID
			docRaw, derr := rec.Document()
			if derr != nil {
				item.Action = "error"
				item.Error = derr.Error()
				result.Errors++
				break
			}
			var doc verifyExternalAgentDocument
			if uerr := json.Unmarshal(docRaw, &doc); uerr != nil {
				item.Action = "error"
				item.Error = uerr.Error()
				result.Errors++
				break
			}
			changed := externalAgentFieldDiffs(&doc, existing)
			item.Changed = changed
			if len(changed) == 0 {
				item.Action = "unchanged"
				result.Unchanged++
				break
			}
			item.Action = "update"
			if apply {
				rec.Version = existing.Version
				updated, uerr := s.UpdateExternalAgent(ctx, rec)
				if uerr != nil {
					item.Action = "error"
					item.Error = uerr.Error()
					result.Errors++
					break
				}
				item.AgentUID = updated.AgentUID
			}
			result.Updated++
		case errors.Is(err, ErrExternalAgentNotFound):
			item.Action = "create"
			if apply {
				desiredCreatedAt := rec.CreatedAt
				created, cerr := s.CreateExternalAgent(ctx, rec)
				if cerr != nil {
					item.Action = "error"
					item.Error = cerr.Error()
					result.Errors++
					break
				}
				item.AgentUID = created.AgentUID
				// Preserve the CR's creation timestamp for timeline fidelity;
				// created_at is otherwise service-owned.
				if !desiredCreatedAt.IsZero() {
					if _, uerr := s.DB.ExecContext(ctx,
						"UPDATE external_agents SET created_at = ? WHERE name = ? AND created_at <> ?",
						desiredCreatedAt.UTC(), name, desiredCreatedAt.UTC()); uerr != nil {
						item.Error = fmt.Sprintf("preserve created_at: %v", uerr)
						result.Errors++
					}
				}
			}
			result.Created++
		default:
			item.Action = "error"
			item.Error = err.Error()
			result.Errors++
		}

		// Worker roster: the authoritative team roster must list the worker.
		// Ensure it here so a fresh res.team_projections import is consistent
		// even when the EA is created after the team. Missing teams are
		// reported but the EA row is still imported with its team_key.
		if item.Action != "error" && rec.Role == ExternalAgentRoleWorker && rec.TeamKey != "" {
			listed, rerr := s.externalAgentRosterState(ctx, rec.TeamKey, name)
			switch {
			case rerr != nil:
				item.Roster = "team_missing"
				item.Error = appendImportError(item.Error, rerr.Error())
				result.Errors++
			case listed:
				item.Roster = "existing"
			case apply:
				if aerr := s.AddExternalAgentToTeamRoster(ctx, rec.TeamKey, name); aerr != nil {
					item.Roster = "add_failed"
					item.Error = appendImportError(item.Error, aerr.Error())
					result.Errors++
				} else {
					item.Roster = "added"
				}
			default:
				item.Roster = "will_add"
			}
		} else if rec.Role != ExternalAgentRoleWorker {
			item.Roster = "not_worker"
			if item.Action != "error" && rec.Role == ExternalAgentRoleSecretary && strings.TrimSpace(rec.OwnerHuman) != "" {
				if _, herr := s.GetHumanByUsername(ctx, rec.OwnerHuman); herr != nil {
					item.OwnerMissing = true
				}
			}
		}
		result.Items = append(result.Items, item)
	}
	return result, nil
}

func appendImportError(existing, extra string) string {
	extra = strings.TrimSpace(extra)
	if extra == "" {
		return existing
	}
	if existing == "" {
		return extra
	}
	return existing + "; " + extra
}

// externalAgentRosterState reports whether the team projection already lists
// the agent in spec.externalAgentMembers.
func (s *SQLStore) externalAgentRosterState(ctx context.Context, teamKey, agentName string) (bool, error) {
	team, err := s.GetTeam(ctx, teamKey)
	if err != nil {
		return false, fmt.Errorf("team %q: %w", teamKey, err)
	}
	var doc TeamDocument
	if err := json.Unmarshal(team.Document, &doc); err != nil {
		return false, fmt.Errorf("team %q projection: %w", teamKey, err)
	}
	for _, ref := range doc.Spec.ExternalAgentMembers {
		if ref.Name == agentName {
			return true, nil
		}
	}
	return false, nil
}
