package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// TeamWriter is the write-through sink of the teams proxy: upsert a team from
// the controller's TeamResponse, or record a deletion tombstone.
type TeamWriter interface {
	UpsertTeamFromResponse(ctx context.Context, resp TeamResponse) error
	MarkTeamDeleted(ctx context.Context, slug string) error
}

// TeamProxy forwards teams create/update/delete to the controller and mirrors
// the outcome into res.teams/projection (A1, R2-5a). The response bytes
// are always the controller's.
type TeamProxy struct {
	Store         TeamWriter
	ControllerURL string
	Client        *http.Client
	Log           *slog.Logger
}

// CreateHTTP mounts POST /api/v1/teams.
func (p *TeamProxy) CreateHTTP() http.Handler { return http.HandlerFunc(p.handleWrite) }

// UpdateHTTP mounts PUT /api/v1/teams/{name}.
func (p *TeamProxy) UpdateHTTP() http.Handler { return http.HandlerFunc(p.handleWrite) }

// DeleteHTTP mounts DELETE /api/v1/teams/{name}.
func (p *TeamProxy) DeleteHTTP() http.Handler { return http.HandlerFunc(p.handleDelete) }

func (p *TeamProxy) handleWrite(w http.ResponseWriter, r *http.Request) {
	up, ok := p.forward(w, r)
	if !ok {
		return
	}
	if up.status >= 200 && up.status <= 299 {
		var resp TeamResponse
		if err := json.Unmarshal(up.body, &resp); err != nil || resp.Name == "" {
			p.logger().Warn("team proxy: cannot decode controller response; read path may be stale",
				"status", up.status, "err", err, "request_id", requestID(r))
		} else if err := p.Store.UpsertTeamFromResponse(r.Context(), resp); err != nil {
			p.logger().Warn("team proxy: write-through failed; read path may be stale",
				"team", resp.Name, "err", err, "request_id", requestID(r))
		}
	}
	writeUpstream(w, up)
}

func (p *TeamProxy) handleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidName, "team name is required")
		return
	}
	up, ok := p.forward(w, r)
	if !ok {
		return
	}
	if up.status == http.StatusNoContent || up.status == http.StatusNotFound {
		if err := p.Store.MarkTeamDeleted(r.Context(), name); err != nil {
			p.logger().Warn("team proxy: tombstone failed; deleted team may still list",
				"team", name, "err", err, "request_id", requestID(r))
		}
	}
	writeUpstream(w, up)
}

// forward streams the inbound request to the controller and buffers the
// bounded response. On transport failure it writes the frozen 502 envelope.
func (p *TeamProxy) forward(w http.ResponseWriter, r *http.Request) (*upstreamResponse, bool) {
	return forwardProxy(w, r, p.ControllerURL, p.Client, p.logger())
}

// RefreshTeam GETs one team from the controller and upserts the projection.
// A 404 records a tombstone; other errors are returned for the handler to log.
func (p *TeamProxy) RefreshTeam(ctx context.Context, name, token string) error {
	status, body, err := p.getController(ctx, "/api/v1/teams/"+name, token)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return p.Store.MarkTeamDeleted(ctx, name)
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("refresh team %q: controller status %d", name, status)
	}
	var resp TeamResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("refresh team %q: decode: %w", name, err)
	}
	if resp.Name == "" {
		return fmt.Errorf("refresh team %q: empty response", name)
	}
	return p.Store.UpsertTeamFromResponse(ctx, resp)
}

// RefreshTeams GETs the controller list and upserts every returned team.
func (p *TeamProxy) RefreshTeams(ctx context.Context, token string) error {
	status, body, err := p.getController(ctx, "/api/v1/teams", token)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("refresh teams: controller status %d", status)
	}
	var list struct {
		Teams []TeamResponse `json:"teams"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return fmt.Errorf("refresh teams: decode: %w", err)
	}
	for _, team := range list.Teams {
		if team.Name == "" {
			continue
		}
		if err := p.Store.UpsertTeamFromResponse(ctx, team); err != nil {
			return err
		}
	}
	return nil
}

func (p *TeamProxy) getController(ctx context.Context, path, token string) (int, []byte, error) {
	if p.ControllerURL == "" {
		return 0, nil, errors.New("controller URL is empty")
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.ControllerURL, "/")+path, nil)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}

func (p *TeamProxy) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// UpsertTeamFromResponse rebuilds the projection from the controller
// TeamResponse. Fields the response does not carry (crd_uid, peerMentions,
// channelPolicy) stay empty; a later CR import can fill them.
func (s *SQLStore) UpsertTeamFromResponse(ctx context.Context, resp TeamResponse) error {
	if resp.Name == "" {
		return fmt.Errorf("resources: upsert team: empty name")
	}
	doc := teamDocumentFromResponse(resp)
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("resources: encode team %q: %w", resp.Name, err)
	}
	if existing, getErr := s.GetTeam(ctx, resp.Name); getErr == nil && len(existing.Document) > 0 {
		merged, mergeErr := mergeProjectionDocument(existing.Document, raw,
			reflect.TypeOf(doc.Spec), reflect.TypeOf(doc.Status), nil, nil)
		if mergeErr != nil {
			return fmt.Errorf("resources: merge team %q: %w", resp.Name, mergeErr)
		}
		// A service-native Team owns spec + metadata. Keep the service row's
		// spec/annotations when a controller response refreshes status.
		if existingGen, _ := teamGeneration(existing.Document); existingGen > 0 {
			var mergedMap, existingMap map[string]json.RawMessage
			if err := json.Unmarshal(merged, &mergedMap); err != nil {
				return fmt.Errorf("resources: decode merged team %q: %w", resp.Name, err)
			}
			if err := json.Unmarshal(existing.Document, &existingMap); err != nil {
				return fmt.Errorf("resources: decode existing team %q: %w", resp.Name, err)
			}
			if rawSpec, ok := existingMap["spec"]; ok {
				mergedMap["spec"] = rawSpec
			}
			if meta, ok := existingMap["metadata"]; ok {
				mergedMap["metadata"] = meta
			}
			merged, err = json.Marshal(mergedMap)
			if err != nil {
				return fmt.Errorf("resources: encode merged team %q: %w", resp.Name, err)
			}
		}
		raw = merged
	}
	_, _, err = s.importTeam(ctx, raw, s.now())
	if err != nil {
		return fmt.Errorf("resources: upsert team %q: %w", resp.Name, err)
	}
	return nil
}

// MarkTeamDeleted records the tombstone that hides a controller-deleted team
// from the read path. An unknown team is a no-op (the controller may know a
// team this service never imported).
func (s *SQLStore) MarkTeamDeleted(ctx context.Context, slug string) error {
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var uid string
		err := tx.QueryRowContext(ctx, "SELECT team_uid FROM teams WHERE team_slug = ? FOR UPDATE", slug).Scan(&uid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("resources: lock team %q for delete: %w", slug, err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO team_deletions (team_uid, deleted_at, reason) VALUES (?, ?, 'controller') "+
				"ON DUPLICATE KEY UPDATE deleted_at = VALUES(deleted_at), reason = VALUES(reason)",
			uid, now); err != nil {
			return fmt.Errorf("resources: tombstone team %q: %w", slug, err)
		}
		return nil
	})
}

// teamDocumentFromResponse reconstructs the projection document from a
// controller TeamResponse. The response carries every field the read API
// renders; CR-only fields not in the response are left empty.
func teamDocumentFromResponse(resp TeamResponse) TeamDocument {
	var doc TeamDocument
	doc.Metadata.Name = resp.Name
	doc.Spec = TeamSpec{
		Description:                  resp.Description,
		TeamName:                     resp.TeamName,
		GitHubRepository:             resp.GitHubRepository,
		LeaderResponsibilities:       resp.LeaderResponsibilities,
		AllowLeaderPromptEdit:        resp.AllowLeaderPromptEdit,
		Admin:                        resp.Admin,
		HumanMembers:                 resp.HumanMembers,
		WorkerMembers:                resp.WorkerMembers,
		ExternalAgentMembers:         resp.ExternalAgentMembers,
		HeartbeatEvery:               resp.HeartbeatEvery,
		SubagentModel:                resp.SubagentModel,
		LlmStreamFirstContentTimeout: resp.LlmStreamFirstContentTimeout,
		LlmStreamIdleTimeout:         resp.LlmStreamIdleTimeout,
		LlmMaxRetries:                resp.LlmMaxRetries,
		LlmBackoffBase:               resp.LlmBackoffBase,
		LlmBackoffCap:                resp.LlmBackoffCap,
		LlmMaxConcurrent:             resp.LlmMaxConcurrent,
		LlmMaxQpm:                    resp.LlmMaxQpm,
		LlmRateLimitPause:            resp.LlmRateLimitPause,
		LlmRateLimitJitter:           resp.LlmRateLimitJitter,
		LlmAcquireTimeout:            resp.LlmAcquireTimeout,
	}
	doc.Status = TeamStatus{
		Phase:          resp.Phase,
		TeamRoomID:     resp.TeamRoomID,
		LeaderDMRoomID: resp.LeaderDMRoomID,
		LeaderReady:    resp.LeaderReady,
		ReadyWorkers:   resp.ReadyWorkers,
		TotalWorkers:   resp.TotalWorkers,
		Message:        resp.Message,
	}
	for name, ports := range resp.WorkerExposedPorts {
		ms := TeamMemberStatus{Name: name}
		for _, p := range ports {
			ms.ExposedPorts = append(ms.ExposedPorts, ExposedPortStatus(p))
		}
		doc.Status.Members = append(doc.Status.Members, ms)
	}
	return doc
}
