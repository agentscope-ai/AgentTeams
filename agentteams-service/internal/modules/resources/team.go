package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// TeamStore is the read face of res.teams plus its controller projection.
// R2-2 is read-only; the write path (import/upsert) arrives with R2-4.
type TeamStore interface {
	ListTeams(ctx context.Context) ([]*TeamRecord, error)
	GetTeam(ctx context.Context, slug string) (*TeamRecord, error)
}

// TeamRecord is one res.teams row joined with team_projections.team_json.
// Document is nil when the projection has not been imported yet; Response
// then falls back to the identity columns.
type TeamRecord struct {
	TeamUID     string
	Slug        string
	DisplayName string
	Status      string
	Document    []byte
}

// TeamDocument mirrors the controller Team object as stored by the importer.
// Only the fields TeamResponse needs are decoded; unknown spec/status fields
// are ignored (they stay in team_json for later slices).
type TeamDocument struct {
	Metadata struct {
		Name        string            `json:"name"`
		UID         string            `json:"uid,omitempty"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata"`
	Spec   TeamSpec   `json:"spec"`
	Status TeamStatus `json:"status"`
}

type TeamSpec struct {
	Description                  string                 `json:"description,omitempty"`
	TeamName                     string                 `json:"teamName,omitempty"`
	Admin                        *TeamAdminSpec         `json:"admin,omitempty"`
	HumanMembers                 []TeamMemberSpec       `json:"humanMembers,omitempty"`
	WorkerMembers                []TeamWorkerRef        `json:"workerMembers,omitempty"`
	ExternalAgentMembers         []TeamExternalAgentRef `json:"externalAgentMembers,omitempty"`
	GitHubRepository             string                 `json:"githubRepository,omitempty"`
	LeaderResponsibilities       string                 `json:"leaderResponsibilities,omitempty"`
	AllowLeaderPromptEdit        bool                   `json:"allowLeaderPromptEdit,omitempty"`
	HeartbeatEvery               string                 `json:"heartbeatEvery,omitempty"`
	SubagentModel                string                 `json:"subagentModel,omitempty"`
	LlmStreamFirstContentTimeout string                 `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string                 `json:"llmStreamIdleTimeout,omitempty"`
	LlmMaxRetries                string                 `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               string                 `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                string                 `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             string                 `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    string                 `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            string                 `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           string                 `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            string                 `json:"llmAcquireTimeout,omitempty"`
}

type TeamAdminSpec struct {
	Name         string `json:"name"`
	MatrixUserID string `json:"matrixUserId,omitempty"`
}

type TeamMemberSpec struct {
	Name         string `json:"name"`
	MatrixUserID string `json:"matrixUserId,omitempty"`
	Role         string `json:"role,omitempty"`
}

type TeamWorkerRef struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// TeamExternalAgentRef mirrors the controller TeamExternalAgentRef: an
// ExternalAgent CR referenced as a container-less Team member. Role is
// "worker" (authoritative roster) or "assistant" (optional display entry).
type TeamExternalAgentRef struct {
	Name string `json:"name"`
	Role string `json:"role,omitempty"`
}

type TeamStatus struct {
	Phase          string             `json:"phase,omitempty"`
	TeamRoomID     string             `json:"teamRoomID,omitempty"`
	LeaderDMRoomID string             `json:"leaderDMRoomID,omitempty"`
	LeaderReady    bool               `json:"leaderReady,omitempty"`
	ReadyWorkers   int                `json:"readyWorkers,omitempty"`
	TotalWorkers   int                `json:"totalWorkers,omitempty"`
	Message        string             `json:"message,omitempty"`
	Members        []TeamMemberStatus `json:"members,omitempty"`
}

type TeamMemberStatus struct {
	Name         string              `json:"name"`
	ExposedPorts []ExposedPortStatus `json:"exposedPorts,omitempty"`
}

type ExposedPortStatus struct {
	Port   int    `json:"port"`
	Domain string `json:"domain"`
}

// TeamSummaryView is the fields=summary projection of a team: the stable
// list-card fields, field order identical to the controller.
type TeamSummaryView struct {
	Name         string   `json:"name"`
	TeamName     string   `json:"teamName,omitempty"`
	Phase        string   `json:"phase"`
	Description  string   `json:"description,omitempty"`
	LeaderName   string   `json:"leaderName"`
	LeaderReady  bool     `json:"leaderReady"`
	ReadyWorkers int      `json:"readyWorkers"`
	TotalWorkers int      `json:"totalWorkers"`
	Message      string   `json:"message,omitempty"`
	WorkerNames  []string `json:"workerNames,omitempty"`
}

// SummaryView projects a full team response down to its list summary.
func (r TeamResponse) SummaryView() TeamSummaryView {
	return TeamSummaryView{
		Name:         r.Name,
		TeamName:     r.TeamName,
		Phase:        r.Phase,
		Description:  r.Description,
		LeaderName:   r.LeaderName,
		LeaderReady:  r.LeaderReady,
		ReadyWorkers: r.ReadyWorkers,
		TotalWorkers: r.TotalWorkers,
		Message:      r.Message,
		WorkerNames:  r.WorkerNames,
	}
}

// teamListProjection is the envelope of a projected list: same shape as
// TeamListResponse, rows are summary views.
type teamListProjection struct {
	Teams []any `json:"teams"`
	Total int   `json:"total"`
}

// TeamResponse mirrors the controller TeamResponse field for field
// (internal/server/types.go:425) and in the same order, so the service
// serializes the exact bytes the controller would.
type TeamResponse struct {
	Name                         string                       `json:"name"`
	TeamName                     string                       `json:"teamName,omitempty"`
	Phase                        string                       `json:"phase"`
	Description                  string                       `json:"description,omitempty"`
	Admin                        *TeamAdminSpec               `json:"admin,omitempty"`
	HumanMembers                 []TeamMemberSpec             `json:"humanMembers,omitempty"`
	WorkerMembers                []TeamWorkerRef              `json:"workerMembers"`
	ExternalAgentMembers         []TeamExternalAgentRef       `json:"externalAgentMembers,omitempty"`
	Members                      []TeamMemberView             `json:"members,omitempty"`
	LeaderName                   string                       `json:"leaderName"`
	HeartbeatEvery               string                       `json:"heartbeatEvery,omitempty"`
	TeamRoomID                   string                       `json:"teamRoomID,omitempty"`
	LeaderDMRoomID               string                       `json:"leaderDMRoomID,omitempty"`
	LeaderReady                  bool                         `json:"leaderReady"`
	ReadyWorkers                 int                          `json:"readyWorkers"`
	TotalWorkers                 int                          `json:"totalWorkers"`
	Message                      string                       `json:"message,omitempty"`
	WorkerNames                  []string                     `json:"workerNames,omitempty"`
	WorkerExposedPorts           map[string][]ExposedPortInfo `json:"workerExposedPorts,omitempty"`
	GitHubRepository             string                       `json:"githubRepository,omitempty"`
	LeaderResponsibilities       string                       `json:"leaderResponsibilities,omitempty"`
	AllowLeaderPromptEdit        bool                         `json:"allowLeaderPromptEdit,omitempty"`
	SubagentModel                string                       `json:"subagentModel,omitempty"`
	LlmStreamFirstContentTimeout string                       `json:"llmStreamFirstContentTimeout,omitempty"`
	LlmStreamIdleTimeout         string                       `json:"llmStreamIdleTimeout,omitempty"`
	LlmMaxRetries                string                       `json:"llmMaxRetries,omitempty"`
	LlmBackoffBase               string                       `json:"llmBackoffBase,omitempty"`
	LlmBackoffCap                string                       `json:"llmBackoffCap,omitempty"`
	LlmMaxConcurrent             string                       `json:"llmMaxConcurrent,omitempty"`
	LlmMaxQpm                    string                       `json:"llmMaxQpm,omitempty"`
	LlmRateLimitPause            string                       `json:"llmRateLimitPause,omitempty"`
	LlmRateLimitJitter           string                       `json:"llmRateLimitJitter,omitempty"`
	LlmAcquireTimeout            string                       `json:"llmAcquireTimeout,omitempty"`
}

// TeamMemberView is the detail-only member projection returned by
// GET /api/v1/teams/{name}; list responses omit it, matching the controller.
type TeamMemberView struct {
	Name                        string   `json:"name"`
	Role                        string   `json:"role"`
	MatrixUserID                string   `json:"matrixUserID,omitempty"`
	Runtime                     string   `json:"runtime,omitempty"`
	Phase                       string   `json:"phase"`
	State                       string   `json:"state,omitempty"`
	Skills                      []string `json:"skills,omitempty"`
	NativeCoordinationSupported bool     `json:"nativeCoordinationSupported"`
}

func nativeCoordinationSupported(runtime string) bool {
	switch runtime {
	case "qwenpaw", "openclaw", "hermes", "deepseek-harness", "openhuman", "codex", "opencode", "qoder", "claudecode", "pi":
		return true
	default:
		return false
	}
}

// Response renders the controller shape. With a projection it is a pure
// function of the imported Team object (same derivations as teamToResponse);
// without one it falls back to the identity columns.
func (r *TeamRecord) Response() TeamResponse {
	if len(r.Document) > 0 {
		var doc TeamDocument
		if err := json.Unmarshal(r.Document, &doc); err == nil {
			return doc.response(r.Slug)
		}
	}
	return TeamResponse{
		Name:          r.Slug,
		TeamName:      teamNameOr(r.DisplayName, r.Slug),
		Phase:         phaseOr(r.Status),
		WorkerMembers: nil,
		LeaderName:    "",
	}
}

func (d *TeamDocument) response(fallbackName string) TeamResponse {
	name := d.Metadata.Name
	if name == "" {
		name = fallbackName
	}
	resp := TeamResponse{
		Name:                         name,
		TeamName:                     teamNameOr(d.Spec.TeamName, name),
		Phase:                        phaseOr(d.Status.Phase),
		Description:                  d.Spec.Description,
		Admin:                        d.Spec.Admin,
		HumanMembers:                 d.Spec.HumanMembers,
		WorkerMembers:                d.Spec.WorkerMembers,
		ExternalAgentMembers:         d.Spec.ExternalAgentMembers,
		GitHubRepository:             d.Spec.GitHubRepository,
		LeaderResponsibilities:       d.Spec.LeaderResponsibilities,
		AllowLeaderPromptEdit:        d.Spec.AllowLeaderPromptEdit,
		HeartbeatEvery:               d.Spec.HeartbeatEvery,
		TeamRoomID:                   d.Status.TeamRoomID,
		LeaderDMRoomID:               d.Status.LeaderDMRoomID,
		LeaderReady:                  d.Status.LeaderReady,
		ReadyWorkers:                 d.Status.ReadyWorkers,
		TotalWorkers:                 d.Status.TotalWorkers,
		Message:                      d.Status.Message,
		SubagentModel:                d.Spec.SubagentModel,
		LlmStreamFirstContentTimeout: d.Spec.LlmStreamFirstContentTimeout,
		LlmStreamIdleTimeout:         d.Spec.LlmStreamIdleTimeout,
		LlmMaxRetries:                d.Spec.LlmMaxRetries,
		LlmBackoffBase:               d.Spec.LlmBackoffBase,
		LlmBackoffCap:                d.Spec.LlmBackoffCap,
		LlmMaxConcurrent:             d.Spec.LlmMaxConcurrent,
		LlmMaxQpm:                    d.Spec.LlmMaxQpm,
		LlmRateLimitPause:            d.Spec.LlmRateLimitPause,
		LlmRateLimitJitter:           d.Spec.LlmRateLimitJitter,
		LlmAcquireTimeout:            d.Spec.LlmAcquireTimeout,
	}
	for _, ref := range d.Spec.WorkerMembers {
		if ref.Role == "team_leader" {
			resp.LeaderName = ref.Name
			continue
		}
		resp.WorkerNames = append(resp.WorkerNames, ref.Name)
	}
	for _, ms := range d.Status.Members {
		if len(ms.ExposedPorts) == 0 {
			continue
		}
		if resp.WorkerExposedPorts == nil {
			resp.WorkerExposedPorts = make(map[string][]ExposedPortInfo)
		}
		for _, p := range ms.ExposedPorts {
			resp.WorkerExposedPorts[ms.Name] = append(resp.WorkerExposedPorts[ms.Name], ExposedPortInfo(p))
		}
	}
	return resp
}

func teamNameOr(specName, name string) string {
	if specName != "" {
		return specName
	}
	return name
}

func phaseOr(phase string) string {
	if phase == "" {
		return "Pending"
	}
	return phase
}

const selectTeamColumns = "t.team_uid, t.team_slug, COALESCE(t.display_name, ''), t.status, p.team_json"

// teamSelectFrom joins the optional projection and filters tombstoned teams.
// The tombstone is a separate table because ALTER on workers/teams is not
// idempotent on MySQL (R2-5a).
const teamSelectFrom = " FROM teams t LEFT JOIN team_projections p ON p.team_uid = t.team_uid" +
	" LEFT JOIN team_deletions d ON d.team_uid = t.team_uid WHERE d.team_uid IS NULL"

// ListTeams returns every res.teams row joined with its optional projection,
// ordered by slug for stable list bodies.
func (s *SQLStore) ListTeams(ctx context.Context) ([]*TeamRecord, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT "+selectTeamColumns+teamSelectFrom+" ORDER BY t.team_slug ASC")
	if err != nil {
		return nil, fmt.Errorf("resources: list teams: %w", err)
	}
	defer rows.Close()
	var out []*TeamRecord
	for rows.Next() {
		rec, err := scanTeamRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("resources: list teams: %w", err)
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resources: list teams: %w", err)
	}
	return out, nil
}

// GetTeam reads one team by its public slug.
func (s *SQLStore) GetTeam(ctx context.Context, slug string) (*TeamRecord, error) {
	rec, err := scanTeamRecord(s.DB.QueryRowContext(ctx,
		"SELECT "+selectTeamColumns+teamSelectFrom+" AND t.team_slug = ?", slug))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("resources: team %q: %w", slug, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("resources: get team %q: %w", slug, err)
	}
	return rec, nil
}

func scanTeamRecord(scanner interface{ Scan(...any) error }) (*TeamRecord, error) {
	var rec TeamRecord
	if err := scanner.Scan(&rec.TeamUID, &rec.Slug, &rec.DisplayName, &rec.Status, &rec.Document); err != nil {
		return nil, err
	}
	return &rec, nil
}

var _ TeamStore = (*SQLStore)(nil)
