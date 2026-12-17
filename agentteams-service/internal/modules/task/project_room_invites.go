package task

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// projectRoomInviteBatchSize bounds the IN lists used by the batched
// member and human lookups.
const projectRoomInviteBatchSize = 500

// ProjectRoomInvitesPath is the controller-facing route. The service mounts
// it directly with httpapi.InternalAuth, outside the claims-guarded module
// internal mux.
const ProjectRoomInvitesPath = "/internal/v1/projects/room-invites"

// ProjectRoomAccessPath returns the project ACL principal aliases of active
// primary project rooms so the controller can invite external agents whose
// role-derived scope matches a room without reimplementing ACL storage.
const ProjectRoomAccessPath = "/internal/v1/projects/room-access"

// ProjectRoomInvite is one direct human project ACL grant paired with the
// Matrix user id to invite to the project's active primary room.
type ProjectRoomInvite struct {
	RoomID       string `json:"room_id"`
	MatrixUserID string `json:"matrix_user_id"`
}

type projectRoomInvitesResponse struct {
	Invites []ProjectRoomInvite `json:"invites"`
}

type projectRoomInviteRoom struct {
	roomID     string
	projectUID string
}

// ProjectRoomAccess is one active primary project room paired with the
// project's ACL grants: direct project_members principals and project_teams
// team identities, each expanded to its username/slug aliases.
type ProjectRoomAccess struct {
	RoomID     string   `json:"room_id"`
	ProjectUID string   `json:"project_uid"`
	Members    []string `json:"members"`
	Teams      []string `json:"teams"`
}

type projectRoomAccessResponse struct {
	Rooms []ProjectRoomAccess `json:"rooms"`
}

// invitationHumanDocument is the subset of a Human CR projection needed to
// decide whether a direct human grant can be invited to a project room.
// encoding/json matches matrixUserID case-insensitively, so the
// matrixUserId spelling from the design is accepted too.
type invitationHumanDocument struct {
	Status struct {
		Phase        string `json:"phase"`
		MatrixUserID string `json:"matrixUserID"`
	} `json:"status"`
}

// ListProjectRoomInvites returns the direct-human invitation targets for
// active primary project rooms. The ACL authority is work.project_members;
// res.project_rooms supplies the room binding and res.humans supplies the
// live identity. Only direct human principals that resolve to an Active
// human with a Matrix user id are returned: team-derived grants, worker
// principals, deleted or inactive humans, and non-primary, task, or
// invalidated rooms are excluded. The call is read-only and batches its
// cross-schema lookups.
func (s *Store) ListProjectRoomInvites(ctx context.Context) ([]ProjectRoomInvite, error) {
	invites := make([]ProjectRoomInvite, 0)
	if s.DB == nil || s.Res == nil {
		return invites, nil
	}

	rooms, err := s.listActivePrimaryProjectRooms(ctx)
	if err != nil {
		return nil, err
	}
	if len(rooms) == 0 {
		return invites, nil
	}

	projectUIDs := make([]string, 0, len(rooms))
	seenProject := make(map[string]bool, len(rooms))
	for _, room := range rooms {
		if room.projectUID == "" || seenProject[room.projectUID] {
			continue
		}
		seenProject[room.projectUID] = true
		projectUIDs = append(projectUIDs, room.projectUID)
	}
	sort.Strings(projectUIDs)

	refsByProject, refs, err := s.listDirectProjectMemberRefs(ctx, projectUIDs)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return invites, nil
	}

	matrixByUID, matrixByUsername, err := s.resolveActiveHumanMatrixIDs(ctx, refs)
	if err != nil {
		return nil, err
	}

	seenInvite := make(map[string]bool)
	for _, room := range rooms {
		for _, ref := range refsByProject[room.projectUID] {
			matrixUserID := matrixByUID[ref]
			if matrixUserID == "" {
				matrixUserID = matrixByUsername[ref]
			}
			if matrixUserID == "" {
				continue
			}
			key := room.roomID + "\x00" + matrixUserID
			if seenInvite[key] {
				continue
			}
			seenInvite[key] = true
			invites = append(invites, ProjectRoomInvite{
				RoomID:       room.roomID,
				MatrixUserID: matrixUserID,
			})
		}
	}
	sort.Slice(invites, func(i, j int) bool {
		if invites[i].RoomID != invites[j].RoomID {
			return invites[i].RoomID < invites[j].RoomID
		}
		return invites[i].MatrixUserID < invites[j].MatrixUserID
	})
	return invites, nil
}

func (s *Store) listActivePrimaryProjectRooms(ctx context.Context) ([]projectRoomInviteRoom, error) {
	rows, err := s.Res.QueryContext(ctx,
		"SELECT room_id, project_uid FROM project_rooms WHERE role = 'project' AND is_primary = 1 AND invalidated_at IS NULL ORDER BY room_id, project_uid")
	if err != nil {
		return nil, fmt.Errorf("task: list project room invite rooms: %w", err)
	}
	defer rows.Close()
	out := make([]projectRoomInviteRoom, 0, 8)
	for rows.Next() {
		var room projectRoomInviteRoom
		if err := rows.Scan(&room.roomID, &room.projectUID); err != nil {
			return nil, fmt.Errorf("task: scan project room invite room: %w", err)
		}
		room.roomID = strings.TrimSpace(room.roomID)
		room.projectUID = strings.TrimSpace(room.projectUID)
		if room.roomID == "" || room.projectUID == "" {
			continue
		}
		out = append(out, room)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("task: list project room invite rooms: %w", err)
	}
	return out, nil
}

// ListProjectRoomAccess returns the ACL principal sets for every active
// primary project room. It is read-only and batch-sized; a missing resources
// projection degrades to the stored identities without alias expansion.
func (s *Store) ListProjectRoomAccess(ctx context.Context) ([]ProjectRoomAccess, error) {
	out := make([]ProjectRoomAccess, 0)
	if s.DB == nil || s.Res == nil {
		return out, nil
	}
	rooms, err := s.listActivePrimaryProjectRooms(ctx)
	if err != nil {
		return nil, err
	}
	if len(rooms) == 0 {
		return out, nil
	}
	projectUIDs := make([]string, 0, len(rooms))
	seenProject := make(map[string]bool, len(rooms))
	for _, room := range rooms {
		if room.projectUID == "" || seenProject[room.projectUID] {
			continue
		}
		seenProject[room.projectUID] = true
		projectUIDs = append(projectUIDs, room.projectUID)
	}
	sort.Strings(projectUIDs)

	refsByProject, _, err := s.listDirectProjectMemberRefs(ctx, projectUIDs)
	if err != nil {
		return nil, err
	}
	teamsByProject := make(map[string][]string, len(projectUIDs))
	for start := 0; start < len(projectUIDs); start += projectRoomInviteBatchSize {
		end := start + projectRoomInviteBatchSize
		if end > len(projectUIDs) {
			end = len(projectUIDs)
		}
		chunk := projectUIDs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i := range chunk {
			args[i] = chunk[i]
		}
		rows, err := s.DB.QueryContext(ctx,
			"SELECT project_uid, team_uid FROM project_teams WHERE project_uid IN ("+placeholders+") ORDER BY project_uid, team_uid",
			args...)
		if err != nil {
			return nil, fmt.Errorf("task: list project room access teams: %w", err)
		}
		for rows.Next() {
			var projectUID, teamUID string
			if err := rows.Scan(&projectUID, &teamUID); err != nil {
				rows.Close()
				return nil, fmt.Errorf("task: scan project room access team: %w", err)
			}
			projectUID = strings.TrimSpace(projectUID)
			teamUID = strings.TrimSpace(teamUID)
			if projectUID != "" && teamUID != "" {
				teamsByProject[projectUID] = append(teamsByProject[projectUID], teamUID)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("task: list project room access teams: %w", err)
		}
		_ = rows.Close()
	}

	membersByProject := make(map[string][]string, len(projectUIDs))
	for projectUID, refs := range refsByProject {
		membersByProject[projectUID] = s.expandHumanAliases(ctx, refs)
	}
	for projectUID, refs := range teamsByProject {
		expanded := make([]string, 0, len(refs))
		seen := map[string]bool{}
		for _, ref := range refs {
			for _, alias := range s.expandTeamRefs(ctx, ref) {
				if !seen[alias] {
					seen[alias] = true
					expanded = append(expanded, alias)
				}
			}
		}
		sort.Strings(expanded)
		teamsByProject[projectUID] = expanded
	}

	for _, room := range rooms {
		members := membersByProject[room.projectUID]
		if members == nil {
			members = []string{}
		}
		teams := teamsByProject[room.projectUID]
		if teams == nil {
			teams = []string{}
		}
		out = append(out, ProjectRoomAccess{
			RoomID:     room.roomID,
			ProjectUID: room.projectUID,
			Members:    members,
			Teams:      teams,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].RoomID != out[j].RoomID {
			return out[i].RoomID < out[j].RoomID
		}
		return out[i].ProjectUID < out[j].ProjectUID
	})
	return out, nil
}

// listDirectProjectMemberRefs batches the work.project_members lookup for
// the active primary project rooms and returns the direct principal refs
// (human uid or username aliases) per project plus the distinct ref set.
func (s *Store) listDirectProjectMemberRefs(ctx context.Context, projectUIDs []string) (map[string][]string, []string, error) {
	refsByProject := make(map[string][]string, len(projectUIDs))
	refSet := make(map[string]bool)
	for start := 0; start < len(projectUIDs); start += projectRoomInviteBatchSize {
		end := start + projectRoomInviteBatchSize
		if end > len(projectUIDs) {
			end = len(projectUIDs)
		}
		chunk := projectUIDs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i := range chunk {
			args[i] = chunk[i]
		}
		rows, err := s.DB.QueryContext(ctx,
			"SELECT project_uid, principal_uid FROM project_members WHERE project_uid IN ("+placeholders+") ORDER BY project_uid, principal_uid",
			args...)
		if err != nil {
			return nil, nil, fmt.Errorf("task: list direct project members: %w", err)
		}
		for rows.Next() {
			var projectUID, principalUID string
			if err := rows.Scan(&projectUID, &principalUID); err != nil {
				rows.Close()
				return nil, nil, fmt.Errorf("task: scan direct project member: %w", err)
			}
			projectUID = strings.TrimSpace(projectUID)
			ref := strings.TrimSpace(principalUID)
			if projectUID == "" || ref == "" {
				continue
			}
			refsByProject[projectUID] = append(refsByProject[projectUID], ref)
			refSet[ref] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("task: list direct project members: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, nil, fmt.Errorf("task: close direct project members: %w", err)
		}
	}
	refs := make([]string, 0, len(refSet))
	for ref := range refSet {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return refsByProject, refs, nil
}

// resolveActiveHumanMatrixIDs batch-resolves principal refs against the live
// res.humans projection, excluding human_deletions and non-Active phases.
// Both the immutable human_uid and username aliases are indexed; the caller
// prefers the human_uid alias when a ref matches both.
func (s *Store) resolveActiveHumanMatrixIDs(ctx context.Context, refs []string) (map[string]string, map[string]string, error) {
	byUID := make(map[string]string)
	byUsername := make(map[string]string)
	for start := 0; start < len(refs); start += projectRoomInviteBatchSize {
		end := start + projectRoomInviteBatchSize
		if end > len(refs) {
			end = len(refs)
		}
		chunk := refs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, 2*len(chunk))
		for _, ref := range chunk {
			args = append(args, ref)
		}
		for _, ref := range chunk {
			args = append(args, ref)
		}
		rows, err := s.Res.QueryContext(ctx,
			"SELECT h.human_uid, h.username, h.human_json FROM humans h "+
				"LEFT JOIN human_deletions d ON d.human_uid = h.human_uid "+
				"WHERE d.human_uid IS NULL AND (h.human_uid IN ("+placeholders+") OR h.username IN ("+placeholders+"))",
			args...)
		if err != nil {
			return nil, nil, fmt.Errorf("task: resolve project room invite humans: %w", err)
		}
		for rows.Next() {
			var humanUID, username string
			var document []byte
			if err := rows.Scan(&humanUID, &username, &document); err != nil {
				rows.Close()
				return nil, nil, fmt.Errorf("task: scan project room invite human: %w", err)
			}
			var doc invitationHumanDocument
			if err := json.Unmarshal(document, &doc); err != nil {
				// A malformed projection row must not block the whole batch.
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(doc.Status.Phase), "Active") {
				continue
			}
			matrixUserID := strings.TrimSpace(doc.Status.MatrixUserID)
			if matrixUserID == "" {
				continue
			}
			humanUID = strings.TrimSpace(humanUID)
			username = strings.TrimSpace(username)
			if humanUID != "" {
				byUID[humanUID] = matrixUserID
			}
			if username != "" {
				byUsername[username] = matrixUserID
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("task: resolve project room invite humans: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, nil, fmt.Errorf("task: close project room invite humans: %w", err)
		}
	}
	return byUID, byUsername, nil
}

// ProjectRoomInvitesHandler serves the controller-facing invitation-target
// endpoint; the service mounts it with httpapi.InternalAuth.
type ProjectRoomInvitesHandler struct {
	Store *Store
}

// ListHTTP serves GET /internal/v1/projects/room-invites.
func (h *ProjectRoomInvitesHandler) ListHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.Store == nil {
			writeTaskError(w, fmt.Errorf("task: project room invites: store not configured"))
			return
		}
		invites, err := h.Store.ListProjectRoomInvites(r.Context())
		if err != nil {
			writeTaskError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, projectRoomInvitesResponse{Invites: invites})
	}
}

// ProjectRoomAccessHandler serves the project-room ACL aliases endpoint; the
// service mounts it with httpapi.InternalAuth.
type ProjectRoomAccessHandler struct {
	Store *Store
}

// ListHTTP serves GET /internal/v1/projects/room-access.
func (h *ProjectRoomAccessHandler) ListHTTP() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.Store == nil {
			writeTaskError(w, fmt.Errorf("task: project room access: store not configured"))
			return
		}
		rooms, err := h.Store.ListProjectRoomAccess(r.Context())
		if err != nil {
			writeTaskError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, projectRoomAccessResponse{Rooms: rooms})
	}
}
