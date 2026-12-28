package task

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// resolveProjectRef resolves a project path reference (uid, legacy project
// key, or work.project_aliases alias) to the canonical project_uid within the
// caller's key/alias scope. An unknown reference is returned unchanged so each
// handler keeps its existing 404 / hidden-denial behaviour; an ambiguous key
// or alias returns ErrProjectAmbiguous so the handler answers 409 instead of
// guessing a row. Handlers use this where the route addresses a project
// (lifecycle actions, history, meta commit, ACL routes); read routes already
// resolve through Store.GetProjectByRef.
func (h *Handler) resolveProjectRef(ctx context.Context, r *http.Request, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || h == nil || h.Store == nil || h.Store.DB == nil {
		return ref, nil
	}
	uid, err := h.Store.ResolveProjectUID(ctx, ref, CallerProjectRefScope(CallerFromRequest(r)))
	if err == nil && uid != "" {
		return uid, nil
	}
	if errors.Is(err, ErrProjectAmbiguous) {
		return "", err
	}
	// Unknown or unavailable resolution keeps the historical fallback: the
	// handler addresses the raw ref and its next gate (ACL load / store read)
	// applies the real 404 or failure. Only ambiguity is a hard 409 here.
	return ref, nil
}

type projectView struct {
	UID          string   `json:"project_uid"`
	Key          string   `json:"project_key"`
	OwnerScope   string   `json:"owner_scope"`
	OwnerTeamID  string   `json:"owner_team_id,omitempty"`
	Name         string   `json:"name"`
	Status       string   `json:"status"`
	Standalone   bool     `json:"standalone"`
	PauseSources []string `json:"pause_sources,omitempty"`
	Version      int64    `json:"version"`
	CreatedAt    string   `json:"created_at"`
	UpdatedAt    string   `json:"updated_at"`
}

func toProjectView(p *Project) projectView {
	standalone := p.Standalone || p.OwnerScope == "global"
	if p.Metadata != nil {
		if v, ok := p.Metadata["standalone"].(bool); ok {
			standalone = v
		}
	}
	return projectView{
		UID: p.UID, Key: p.Key, OwnerScope: p.OwnerScope, OwnerTeamID: p.OwnerTeamID,
		Name: p.Name, Status: p.Status, Standalone: standalone, PauseSources: p.PauseSources, Version: p.Version,
		CreatedAt: p.CreatedAt.Format(timeFormat), UpdatedAt: p.UpdatedAt.Format(timeFormat),
	}
}

const timeFormat = "2006-01-02T15:04:05.999999Z07:00"

// projectRoomIDPattern mirrors the Matrix room-id shape used by the legacy
// importer (13/28 §4.4): one sigil-prefixed opaque id plus a server suffix.
var projectRoomIDPattern = regexp.MustCompile(`^![^:]+:.+$`)

// validProjectRoomKind accepts only the project-owned room kind for a
// role=project binding. Team/worker/direct rooms are runtime collaboration
// rooms and must never become a project's primary room.
func validProjectRoomKind(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "", "project_room":
		return true
	default:
		return false
	}
}

func (h *Handler) createTask(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID              string `json:"id"`
		ProjectUID      string `json:"project_uid"`
		ParentTaskID    string `json:"parent_task_id"`
		ExecutingTeamID string `json:"executing_team_id"`
		TaskKind        string `json:"task_kind"`
		TeamID          string `json:"team_id"`
		MainTaskID      string `json:"main_task_id"`
		Title           string `json:"title"`
		Description     string `json:"description"`
		Priority        int    `json:"priority"`
		AssigneeType    string `json:"assignee_type"`
		AssigneeID      string `json:"assignee_id"`
		DecisionClass   string `json:"decision_class"`
		// (c)/(b)): lineage + origin family, writable only here
		// (the create path is the only write authority for these columns).
		RetryOfTaskID      string `json:"retry_of_task_id"`
		SourceEventID      string `json:"source_event_id"`
		FinalRecipientType string `json:"final_recipient_type"`
		FinalRecipientID   string `json:"final_recipient_id"`
		DispatchAgentID    string `json:"dispatch_agent_id"`
		// (lossless-migration pin): the whole protocol meta.json document
		// arrives as the initial metadata_json residual (r1Backend.CreateTaskMeta
		// sends it verbatim). The create path must persist it: the residual is
		// the round-trip base, so a dropped residual makes the first read-back
		// lossy (create → read → commit would silently truncate the document).
		MetadataJSON json.RawMessage `json:"metadata_json"`
		// rooms (先项目再房间): the leader-pulled Matrix room this task
		// is discussed in (tasks.origin_room_id). The explicit field wins;
		// the legacy protocol meta.json residual is the fallback for
		// callers that only carry the document.
		RoomID string `json:"room_id"`
		// Standalone explicitly permits a task without project context: the
		// service materialises a standalone project (owner_scope=global) and
		// the task joins it. Without this flag a project-less create is a 400.
		Standalone bool `json:"standalone"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	if len(body.MetadataJSON) > 0 && string(body.MetadataJSON) != "null" {
		var probe map[string]any
		if err := json.Unmarshal(body.MetadataJSON, &probe); err != nil {
			writeTaskError(w, invalidRequest("task: create: metadata_json must be a JSON object"))
			return
		}
	}
	// 13/21 §4.2 allows a Worker to create a task only with the project
	// task:create capability. That capability has no service claims or ACL
	// representation, so Worker creation is refused before it can create a
	// standalone project or attach a task to a project.
	if !workerTaskCreateAllowed(CallerFromRequest(r).ActorType) {
		writeTaskError(w, ErrForbidden)
		return
	}
	c := CallerFromRequest(r)
	refScope := CallerProjectRefScope(c)
	// rooms: resolve the task origin room from the explicit field or
	// the legacy protocol meta.json residual shapes.
	roomID := resolveTaskOriginRoom(body.RoomID, body.MetadataJSON)
	// A-side room->project inference (SPEC-PROJECT-UID-CA v2): when the
	// task carries no explicit project and its origin room is a bound
	// project room, the binding fills the project so the task joins the
	// project's ACL scope (the existing explicit path below then runs
	// unchanged). An explicit project_uid always wins, a lookup error
	// fails the create (never an unlinked task = the defect this
	// inference closes), and an unbound room stays project-less (A1).
	if body.ProjectUID == "" && roomID != "" {
		uid, err := h.Store.GetProjectUIDByRoom(r.Context(), roomID)
		if err != nil {
			writeTaskError(w, err)
			return
		}
		body.ProjectUID = uid
	}
	ensuredStandalone := false
	if body.ProjectUID == "" {
		if !body.Standalone {
			writeTaskError(w, invalidRequest("task: create: project_uid is required (or pass standalone=true for an explicit standalone task)"))
			return
		}
		standaloneCaller := c
		// Impersonation guard (the project-less path has always enforced
		// this): a non-admin caller may only materialise a standalone task
		// for its own team, never for a foreign one.
		if tid := strings.TrimSpace(body.TeamID); tid != "" && !standaloneCaller.IsAdmin() && tid != standaloneCaller.TeamUID {
			writeTaskError(w, ErrForbidden)
			return
		}
		scope := strings.TrimSpace(body.TeamID)
		if scope == "" {
			scope = strings.TrimSpace(standaloneCaller.TeamUID)
		}
		if scope == "" {
			scope = strings.TrimSpace(standaloneCaller.ActorID)
		}
		p, perr := h.Store.EnsureStandaloneProject(r.Context(), actorOf(r), scope)
		if perr != nil {
			writeTaskError(w, perr)
			return
		}
		body.ProjectUID = p.UID
		ensuredStandalone = true
	}
	if body.ID == "" {
		body.ID = NewID()
	}
	// A1: the project is optional. Project tasks stay under the project ACL;
	// project-less tasks scope to the caller's own team (or agent/principal
	// when the caller has no team).
	var ownerTeam, projectKey string
	if body.ProjectUID != "" {
		// Accept a project reference (uid, legacy project key, or alias). An
		// exact uid keeps its single lookup; a key/alias resolves through
		// ResolveProjectUID in the caller's key/alias scope, and the task
		// joins the canonical project. An ambiguous key/alias (same key in
		// two addressable scopes) fails closed with a typed 409 rather than
		// landing the task in whichever row was read first. The row load
		// happens before the ACL check so the ACL is evaluated on the
		// canonical uid a key-addressed create resolves to.
		p, perr := h.Store.GetProject(r.Context(), body.ProjectUID)
		if errors.Is(perr, ErrProjectNotFound) {
			uid, rerr := h.Store.ResolveProjectUID(r.Context(), body.ProjectUID, refScope)
			switch {
			case rerr == nil && uid != "" && uid != body.ProjectUID:
				got, gerr := h.Store.GetProject(r.Context(), uid)
				if gerr != nil {
					perr = gerr
				} else {
					p, perr = got, nil
					body.ProjectUID = uid
				}
			case rerr != nil && !errors.Is(rerr, ErrProjectNotFound):
				perr = rerr
			}
		}
		if perr != nil {
			writeTaskError(w, perr)
			return
		}
		// The standalone project was materialised by this call, so the caller
		// has no pre-existing ACL row yet; its creation is the authorization.
		if !ensuredStandalone {
			if err := h.authorizeProject(r.Context(), r, body.ProjectUID, true); err != nil {
				writeTaskError(w, err)
				return
			}
		}
		ownerTeam = p.OwnerTeamID
		projectKey = p.Key
	} else if body.TeamID != "" && !c.IsAdmin() && body.TeamID != c.TeamUID {
		writeTaskError(w, ErrForbidden)
		return
	}
	a := actorOf(r)
	t := &Task{
		ID: body.ID, ProjectUID: body.ProjectUID, ParentTaskID: body.ParentTaskID, ExecutingTeamID: body.ExecutingTeamID,
		TaskKind: body.TaskKind, TeamID: body.TeamID, MainTaskID: body.MainTaskID,
		Title: body.Title, Description: body.Description, Priority: body.Priority,
		AssigneeType: body.AssigneeType, AssigneeID: body.AssigneeID, DecisionClass: body.DecisionClass,
		CreatorType: a.Type, CreatorID: a.ID,
		RetryOfTaskID: body.RetryOfTaskID, SourceEventID: body.SourceEventID,
		FinalRecipientType: body.FinalRecipientType, FinalRecipientID: body.FinalRecipientID,
		DispatchAgentID: body.DispatchAgentID, MetadataJSON: body.MetadataJSON,
		OriginRoomID: roomID, Standalone: ensuredStandalone,
	}
	if t.TeamID == "" {
		t.TeamID = ownerTeam
	}
	resolveScope(t, c)
	created, err := h.Store.Create(r.Context(), t, a)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	v := toView(created)
	v.ProjectKey = projectKey
	writeJSON(w, http.StatusCreated, v)
}

// resolveTaskOriginRoom picks the task origin room (rooms, 先项目再房间).
// Priority: the explicit typed field, then the legacy protocol meta.json
// residual (metadata_json), which carries the provenance in one of three
// shapes: room_id (legacy task meta, 16-数据模型 §1.3), source_room_id
// (controller handoff meta document), task_origin.room_id (same document,
// nested). A malformed residual never fails the create - the task
// proceeds unbound rather than erroring on provenance.
func resolveTaskOriginRoom(explicit string, metaJSON json.RawMessage) string {
	if roomID := strings.TrimSpace(explicit); roomID != "" {
		return roomID
	}
	if len(metaJSON) == 0 || string(metaJSON) == "null" {
		return ""
	}
	var metaDoc struct {
		RoomID       string `json:"room_id"`
		SourceRoomID string `json:"source_room_id"`
		TaskOrigin   struct {
			RoomID string `json:"room_id"`
		} `json:"task_origin"`
	}
	if err := json.Unmarshal(metaJSON, &metaDoc); err != nil {
		return ""
	}
	switch {
	case metaDoc.RoomID != "":
		return metaDoc.RoomID
	case metaDoc.SourceRoomID != "":
		return metaDoc.SourceRoomID
	case metaDoc.TaskOrigin.RoomID != "":
		return metaDoc.TaskOrigin.RoomID
	}
	return ""
}

func (h *Handler) reassign(w http.ResponseWriter, r *http.Request) {
	if rejectExternalActor(w, r) {
		return
	}
	var body struct {
		AssigneeType string `json:"assignee_type"`
		AssigneeID   string `json:"assignee_id"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	or, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeTaskActionRole(r.Context(), r, r.PathValue("id"), "owner", "admin"); err != nil {
		writeTaskError(w, err)
		return
	}
	if !workerTaskCommandAllowed(CallerFromRequest(r).ActorType, "reassign") {
		writeTaskError(w, ErrForbidden)
		return
	}
	t, err := h.Store.ReassignTask(r.Context(), r.PathValue("id"), body.AssigneeType, body.AssigneeID, or, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toView(t))
}

func (h *Handler) createProject(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UID         string `json:"project_uid"`
		Key         string `json:"project_key"`
		OwnerScope  string `json:"owner_scope"`
		OwnerTeamID string `json:"owner_team_id"`
		Name        string `json:"name"`
		// rooms (先项目再房间): the Matrix room the project was
		// initiated from (legacy meta.json source_room_id semantics).
		// Provenance only - projects.origin_room_id, never the
		// project_rooms binding table (16-数据模型 §2.4).
		SourceRoomID string `json:"source_room_id"`
		// ProjectRoomID is the project-owned room created before this call.
		// Non-standalone projects require it; the binding is written in the
		// same service create transaction.
		ProjectRoomID string `json:"project_room_id"`
		RoomKind      string `json:"project_room_kind"`
		Standalone    bool   `json:"standalone"`
		ProjectType   string `json:"project_type"`
		// OwnerHumanUID names the human project owner. A human caller may
		// omit it (defaults to the caller); an agent/manager call must carry
		// it explicitly (or a verified on_behalf_of header). The calling
		// agent is never promoted to owner/admin.
		OwnerHumanUID string `json:"owner_human_uid"`
		// OnBehalfOf is the optional body form of the represented human for
		// callers whose gateway does not forward the claims header.
		OnBehalfOf string `json:"on_behalf_of"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	if body.UID == "" {
		body.UID = NewID()
	}
	if body.Standalone {
		body.OwnerScope, body.OwnerTeamID = "global", ""
	}
	if body.OwnerScope == "" {
		body.OwnerScope = "team"
	}
	if !body.Standalone {
		if body.ProjectRoomID = strings.TrimSpace(body.ProjectRoomID); body.ProjectRoomID == "" {
			writeTaskError(w, invalidRequest("task: project create: project_room_id is required (pass standalone=true only for an explicit standalone project)"))
			return
		}
		if !projectRoomIDPattern.MatchString(body.ProjectRoomID) {
			writeTaskError(w, invalidRequest("task: project create: project_room_id is not a Matrix room id"))
			return
		}
	}
	if !validProjectRoomKind(body.RoomKind) {
		writeTaskError(w, invalidRequest("task: project create: project_room_kind must be project_room; team/worker/direct rooms cannot be project rooms"))
		return
	}
	caller := CallerFromRequest(r)
	onBehalf := strings.TrimSpace(caller.OnBehalfOfID)
	if onBehalf == "" {
		onBehalf = strings.TrimSpace(body.OnBehalfOf)
	}
	ownerHuman := strings.TrimSpace(body.OwnerHumanUID)
	creatorHuman := ""
	if caller.ActorType == "human" {
		creatorHuman = caller.ActorID
		if ownerHuman == "" {
			ownerHuman = caller.ActorID
		}
	} else if onBehalf != "" {
		creatorHuman = onBehalf
		if ownerHuman == "" {
			ownerHuman = onBehalf
		}
	}
	if h.ACL != nil && !body.Standalone && ownerHuman == "" {
		writeTaskError(w, invalidRequest("task: project create: owner_human_uid is required; a non-human caller must name a human owner (or provide on_behalf_of)"))
		return
	}
	if h.ACL != nil && ownerHuman != "" && onBehalf == "" && caller.ActorType != "human" && caller.ActorType != "system" && ownerHuman == caller.ActorID {
		writeTaskError(w, invalidRequest("task: project create: owner must be a human principal, not the calling agent"))
		return
	}
	// A caller authenticated as a Human is itself the authoritative proof
	// for self-ownership; avoid a projection-lag false rejection on create.
	if ownerHuman != "" && h.Store != nil && !(caller.ActorType == "human" && caller.ActorID == ownerHuman) {
		if err := h.Store.validateHumanPrincipal(r.Context(), ownerHuman); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	if h.ACL != nil {
		if err := h.ACL.AuthorizeCreateProject(caller, body.OwnerTeamID); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	p, err := h.Store.CreateProject(r.Context(), &Project{
		UID: body.UID, Key: body.Key, OwnerScope: body.OwnerScope, OwnerTeamID: body.OwnerTeamID, Name: body.Name,
		OriginRoomID: strings.TrimSpace(body.SourceRoomID), ProjectRoomID: strings.TrimSpace(body.ProjectRoomID),
		RoomKind: body.RoomKind, Standalone: body.Standalone, ProjectType: strings.TrimSpace(body.ProjectType),
		OwnerHumanUID: ownerHuman, CreatorHumanUID: creatorHuman,
	}, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, toProjectView(p))
}

func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	caller := CallerFromRequest(r)
	ownerTeam := r.URL.Query().Get("owner_team_id")
	var list []*Project
	var err error
	if h.ACL != nil {
		// Every project list is derived from the work ACL rows: direct
		// project_members plus project_teams grants carrying the caller's
		// team identity (uid or slug alias). The owner_team_id column is
		// no longer a visibility filter.
		list, err = h.Store.ListProjectsForCaller(r.Context(), caller, r.URL.Query().Get("owner_scope"), ownerTeam, r.URL.Query().Get("status"), limit)
	} else {
		list, err = h.Store.ListProjects(r.Context(), r.URL.Query().Get("owner_scope"), ownerTeam, r.URL.Query().Get("status"), limit)
	}
	if err != nil {
		writeTaskError(w, err)
		return
	}
	out := make([]projectView, 0, len(list))
	for _, p := range list {
		out = append(out, toProjectView(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": out})
}

// the response is the FULL project meta document (the PUT
// /projects/{uid}/meta round-trip shape: typed fields + residual metadata
// fields) with the document ETag in the ETag header, so a client can
// read-modify-write the document with If-Match CAS. The document is a
// superset of the previous projectView (same keys, plus the residual
// metadata fields), so existing consumers keep working.
// L1: the path segment may be the project UID or the project key —
// key-addressed detail reads were 404s before this (the Store resolved
// uid only). The row is read-gated on the RESOLVED uid, so a denied read of
// an existing project keeps its 403 and unknown refs stay 404; a
// UID-addressed request behaves exactly like before.
func (h *Handler) getProject(w http.ResponseWriter, r *http.Request) {
	p, err := h.Store.GetProjectByRef(r.Context(), r.PathValue("uid"), CallerProjectRefScope(CallerFromRequest(r)))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	// Project metadata is read-gated like every other project-scoped route
	// (P0-10 matrix): callers need at least read access on the project.
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), p.UID, CallerFromRequest(r), false); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	doc := p.MetaDocument()
	w.Header().Set("ETag", contentETag(doc))
	writeJSON(w, http.StatusOK, doc)
}

// projectRoom / projectRoomsResponse mirror the controller's legacy rooms
// shape field-for-field (L1: the workbench renders both project
// generations through the same contract).
type projectRoom struct {
	RoomID string `json:"room_id"`
	Kind   string `json:"kind"`
	TaskID string `json:"task_id,omitempty"`
	Title  string `json:"title,omitempty"`
}

type projectRoomsResponse struct {
	ProjectID  string        `json:"project_id"`
	TeamID     string        `json:"team_id,omitempty"`
	Rooms      []projectRoom `json:"rooms"`
	Provenance []projectRoom `json:"provenance,omitempty"`
}

// getProjectRooms serves GET {prefix}/projects/{uid}/rooms (L1 rooms
// cutover). The path segment may be the project UID or the project key.
// Room data comes only from the service DB's authoritative fields:
// projects.metadata_json (the committed legacy meta document's room_id /
// project_room_id / source_room_id), projects.origin_room_id,
// res.project_rooms role bindings, and tasks.origin_room_id. Duplicate
// room ids collapse first-wins in the order project > source > task. A
// denied read of an existing project answers 404 not_found — never 403 —
// so project refs stay non-enumerable (the hiding contract, stronger
// here than on the detail endpoint).
func (h *Handler) getProjectRooms(w http.ResponseWriter, r *http.Request) {
	ref := strings.TrimSpace(r.PathValue("uid"))
	if ref == "" {
		writeTaskError(w, invalidRequest("task: rooms requires a project uid or key"))
		return
	}
	p, err := h.Store.GetProjectByRef(r.Context(), ref, CallerProjectRefScope(CallerFromRequest(r)))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), p.UID, CallerFromRequest(r), false); err != nil {
			if errors.Is(err, ErrForbidden) {
				// hiding contract: a denied read of an existing project
				// is indistinguishable from a missing one.
				writeTaskError(w, ErrProjectNotFound)
				return
			}
			writeTaskError(w, err)
			return
		}
	}
	rooms := make([]projectRoom, 0, 4)
	provenance := make([]projectRoom, 0, 4)
	seen := make(map[string]bool)
	addRoom := func(roomID, kind, taskID, title string) {
		roomID = strings.TrimSpace(roomID)
		if roomID == "" || seen[roomID] {
			return
		}
		seen[roomID] = true
		rooms = append(rooms, projectRoom{RoomID: roomID, Kind: kind, TaskID: taskID, Title: title})
	}
	// 1. res.project_rooms role bindings (kind = role) are the ONLY project
	// rooms. Legacy meta/origin/task origin values are provenance, never a
	// binding substitute: a project page that shows a leader DM as its room
	// is exactly the defect this split removes.
	if bings, berr := h.Store.ListResProjectRooms(r.Context(), p.UID); berr == nil {
		for _, b := range bings {
			addRoom(b.RoomID, b.Role, "", p.Name)
		}
	}
	// 2. Provenance (read-only, explicitly not project rooms): committed
	// legacy meta room fields, the project origin room, and task origin
	// rooms. Deduplicated against authoritative bindings first-wins.
	addProvenance := func(roomID, kind, taskID, title string) {
		roomID = strings.TrimSpace(roomID)
		if roomID == "" || seen[roomID] {
			return
		}
		seen[roomID] = true
		provenance = append(provenance, projectRoom{RoomID: roomID, Kind: kind, TaskID: taskID, Title: title})
	}
	if p.Metadata != nil {
		addProvenance(metaString(p.Metadata, "room_id"), "legacy_room", "", p.Name)
		addProvenance(metaString(p.Metadata, "project_room_id"), "legacy_project_room", "", p.Name)
		addProvenance(metaString(p.Metadata, "source_room_id"), "source", "", p.Name)
	}
	addProvenance(p.OriginRoomID, "source", "", p.Name)
	if trooms, terr := h.Store.ListProjectTaskRooms(r.Context(), p.UID); terr == nil {
		for _, t := range trooms {
			title := strings.TrimSpace(t.Title)
			if title == "" {
				title = t.TaskID
			}
			addProvenance(t.RoomID, "task_origin", t.TaskID, title)
		}
	}
	writeJSON(w, http.StatusOK, projectRoomsResponse{ProjectID: p.UID, TeamID: p.OwnerTeamID, Rooms: rooms, Provenance: provenance})
}

// putProjectRoom binds one Matrix room to the project (SPEC-PROJECT-UID-
// CA v2, C-side): the write API for the res.project_rooms bindings that
// getProjectRooms already reads and the createTask A-side inference
// resolves. Body = {room_id, role, is_primary}: role defaults to
// "project" and must stay inside the res schema role enum, is_primary
// defaults to false. room_id is strict: a room already bound to any
// project answers 409 (never last-wins), and a project's second primary
// room answers 409 via the uk_project_primary constraint. The path
// segment may be the project UID or the project key (the resolved UID is
// what lands in the binding row). The ACL is the project-write guard.
func (h *Handler) putProjectRoom(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RoomID    string `json:"room_id"`
		Role      string `json:"role"`
		IsPrimary bool   `json:"is_primary"`
		RoomKind  string `json:"room_kind"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeTaskError(w, err)
		return
	}
	roomID := strings.TrimSpace(body.RoomID)
	if roomID == "" {
		writeTaskError(w, invalidRequest("task: rooms binding requires room_id"))
		return
	}
	if body.Role == "" {
		body.Role = "project"
	}
	switch body.Role {
	case "project", "task", "review", "handoff", "notification":
	default:
		writeTaskError(w, invalidRequest("task: rooms binding role must be one of project, task, review, handoff, notification"))
		return
	}
	switch strings.TrimSpace(body.RoomKind) {
	case "direct_room", "team_room", "worker_room":
		writeTaskError(w, stateConflict("task: rooms binding: "+body.RoomKind+" is a runtime room, not a project room"))
		return
	case "":
		if body.Role == "project" {
			body.RoomKind = "project_room"
		} else if body.Role == "task" {
			body.RoomKind = "task_room"
		}
	}
	if body.Role == "project" && body.RoomKind != "project_room" {
		writeTaskError(w, invalidRequest("task: rooms binding: role=project requires room_kind=project_room"))
		return
	}
	if body.Role == "task" && body.RoomKind != "task_room" {
		writeTaskError(w, invalidRequest("task: rooms binding: role=task requires room_kind=task_room"))
		return
	}
	ref := strings.TrimSpace(r.PathValue("uid"))
	if ref == "" {
		writeTaskError(w, invalidRequest("task: rooms binding requires a project uid or key"))
		return
	}
	// Resolve the project first: the path segment may be the project UID or the
	// project key, and the ACL is keyed by UID. Resolving first is what makes
	// key-addressed room bindings work (they used to answer 404 for a key).
	p, err := h.Store.GetProjectByRef(r.Context(), ref, CallerProjectRefScope(CallerFromRequest(r)))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeProjectAdmin(r.Context(), p.UID, CallerFromRequest(r)); err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.Store.UpsertResProjectRoom(r.Context(), p.UID, roomID, body.Role, body.IsPrimary, body.RoomKind, actorOf(r)); err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"project_uid": p.UID, "room_id": roomID, "role": body.Role, "is_primary": body.IsPrimary,
	})
}

func (h *Handler) deleteProjectRoom(w http.ResponseWriter, r *http.Request) {
	ref := strings.TrimSpace(r.PathValue("uid"))
	roomID := strings.TrimSpace(r.PathValue("roomId"))
	// 通配符段是 URL 转义形态（room id 含 ! 与 :），先解码再与库中 room_id 比对。
	if decoded, uerr := url.PathUnescape(roomID); uerr == nil {
		roomID = strings.TrimSpace(decoded)
	}
	if ref == "" || roomID == "" {
		writeTaskError(w, invalidRequest("task: rooms unbind requires a project uid or key and room id"))
		return
	}
	// Same ref-resolution ordering as putProjectRoom: authorize on the resolved
	// project UID so a key-addressed unbind works too.
	p, err := h.Store.GetProjectByRef(r.Context(), ref, CallerProjectRefScope(CallerFromRequest(r)))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	if err := h.authorizeProjectAdmin(r.Context(), p.UID, CallerFromRequest(r)); err != nil {
		writeTaskError(w, err)
		return
	}
	deleted, derr := h.Store.DeleteResProjectRoom(r.Context(), p.UID, roomID, actorOf(r))
	if derr != nil {
		writeTaskError(w, derr)
		return
	}
	if !deleted {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "not_found", "message": "task: project room is not bound"}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project_uid": p.UID, "room_id": roomID, "deleted": true})
}

func (h *Handler) projectAction(w http.ResponseWriter, r *http.Request, action string) {
	var body struct {
		Source string `json:"source"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeBody(r, &body); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	or, err := parseIfMatch(r)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	switch action {
	case "pause", "resume", "complete", "cancel", "replan":
		// Project-level lifecycle transitions are owner/admin only; generic
		// project write (reviewer/contributor/team rw) is not sufficient.
		err = h.authorizeProjectAdmin(r.Context(), uid, CallerFromRequest(r))
	default:
		err = h.authorizeProject(r.Context(), r, uid, true)
	}
	if err != nil {
		writeTaskError(w, err)
		return
	}
	p, err := h.Store.ProjectAction(r.Context(), uid, action, strings.TrimSpace(body.Source), or, actorOf(r))
	if err != nil {
		writeTaskError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toProjectView(p))
}

// getProjectHistory serves GET /projects/{uid}/history (C① new feature).
// Returns the project lifecycle snapshot list (newest first). Pre-feature
// projects have zero snapshots = honest empty list, not 404.
func (h *Handler) getProjectHistory(w http.ResponseWriter, r *http.Request) {
	uid, rerr := h.resolveProjectRef(r.Context(), r, r.PathValue("uid"))
	if rerr != nil {
		writeTaskError(w, rerr)
		return
	}
	if uid == "" {
		writeTaskError(w, invalidRequest("task: history: uid is required"))
		return
	}
	if h.ACL != nil {
		if err := h.ACL.Authorize(r.Context(), uid, CallerFromRequest(r), false); err != nil {
			writeTaskError(w, err)
			return
		}
	}
	snapshots, err := h.Store.ListProjectHistory(r.Context(), uid)
	if err != nil {
		writeTaskError(w, err)
		return
	}
	type historyView struct {
		SnapshotID int64          `json:"snapshot_id"`
		EventType  string         `json:"event_type"`
		ActorType  string         `json:"actor_type"`
		ActorID    string         `json:"actor_id"`
		State      map[string]any `json:"state"`
		Detail     map[string]any `json:"detail,omitempty"`
		CreatedAt  string         `json:"created_at"`
	}
	views := make([]historyView, 0, len(snapshots))
	for _, s := range snapshots {
		views = append(views, historyView{
			SnapshotID: s.SnapshotID,
			EventType:  s.EventType,
			ActorType:  s.ActorType,
			ActorID:    s.ActorID,
			State:      s.State,
			Detail:     s.Detail,
			CreatedAt:  s.CreatedAt.Format(time.RFC3339Nano),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_uid": uid,
		"snapshots":   views,
		"count":       len(views),
	})
}
