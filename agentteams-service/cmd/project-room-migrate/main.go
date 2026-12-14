// Command project-room-migrate is the non-destructive legacy project-room
// backfill tool (16 数据模型 §2.4; 28 真实语料 §7.6).
//
// It reads work.projects / work.tasks / res.project_rooms and the Matrix
// room.meta state, then reports (default dry-run) the add-only actions:
//   - legacy project_room_id -> project_rooms(role=project) when the room is
//     not a runtime room;
//   - task origin_room_id    -> project_rooms(role=task) when the task has a
//     project and the room is a task room;
//   - invalid bindings (a DM/team/worker room already bound as a project
//     room) are marked invalidated_at, never deleted;
//   - orphan tasks (project_uid NULL) are attached to one legacy standalone
//     project (owner_scope=global, metadata.standalone=true).
//   - with -create-rooms, an active non-standalone project with no valid
//     primary room gets a new Matrix project_room and primary binding;
//     cancelled/standalone projects are never touched.
//
// No room, project, or task is deleted. Use -apply to write.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

type action struct {
	Action   string `json:"action"`
	Entity   string `json:"entity"`
	EntityID string `json:"entity_id"`
	RoomID   string `json:"room_id,omitempty"`
	Role     string `json:"role,omitempty"`
	RoomKind string `json:"room_kind,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type report struct {
	GeneratedAt  string         `json:"generated_at"`
	DryRun       bool           `json:"dry_run"`
	Projects     int            `json:"projects"`
	Tasks        int            `json:"tasks"`
	Rooms        int            `json:"matrix_rooms"`
	Bindings     int            `json:"bindings"`
	OrphanTasks  int            `json:"orphan_tasks"`
	CreatedRooms int            `json:"created_rooms"`
	Actions      []action       `json:"actions"`
	RoomKinds    map[string]int `json:"room_kinds"`
}

type projectRow struct {
	UID, Key, Name, Scope, Status string
	Metadata                      map[string]any
	OriginRoomID                  string
}

type bindingRow struct {
	RoomID, ProjectUID, Role, RoomKind string
	IsPrimary                          bool
	Invalidated                        bool
}

func main() {
	workDSN := flag.String("work-dsn", os.Getenv("AGENTTEAMS_SERVICE_WORK_DSN"), "work schema DSN")
	resDSN := flag.String("res-dsn", os.Getenv("AGENTTEAMS_SERVICE_RES_DSN"), "res schema DSN")
	matrixURL := flag.String("matrix-url", os.Getenv("AGENTTEAMS_MATRIX_URL"), "Matrix homeserver base URL")
	matrixToken := flag.String("matrix-token", os.Getenv("AGENTTEAMS_MATRIX_ADMIN_TOKEN"), "Matrix admin token")
	apply := flag.Bool("apply", false, "write add-only changes (default: dry-run)")
	createRooms := flag.Bool("create-rooms", false, "create a project_room for active non-standalone projects with no primary room (requires -apply to write)")
	reportPath := flag.String("report", "", "report output path (.json)")
	flag.Parse()
	if *workDSN == "" || *resDSN == "" {
		fmt.Fprintln(os.Stderr, "project-room-migrate: -work-dsn and -res-dsn are required")
		os.Exit(2)
	}
	ctx := context.Background()
	work, err := db.Open(ctx, *workDSN)
	if err != nil {
		fatal("open work", err)
	}
	defer work.Close()
	res, err := db.Open(ctx, *resDSN)
	if err != nil {
		fatal("open res", err)
	}
	defer res.Close()
	rep := report{GeneratedAt: time.Now().UTC().Format(time.RFC3339), DryRun: !*apply, Actions: []action{}, RoomKinds: map[string]int{}}
	if err := run(ctx, work, res, *matrixURL, *matrixToken, *apply, *createRooms, &rep); err != nil {
		fatal("migrate", err)
	}
	raw, _ := json.MarshalIndent(rep, "", "  ")
	if *reportPath == "" {
		*reportPath = filepath.Join("state", "r1-2", "PROJECT-ROOM-MIGRATION-"+time.Now().UTC().Format("20060102-150405")+".json")
	}
	if err := os.MkdirAll(filepath.Dir(*reportPath), 0o755); err != nil {
		fatal("mkdir report", err)
	}
	if err := os.WriteFile(*reportPath, raw, 0o644); err != nil {
		fatal("write report", err)
	}
	fmt.Printf("project-room-migrate: %d action(s), dry_run=%v, report=%s\n", len(rep.Actions), rep.DryRun, *reportPath)
}

func fatal(what string, err error) {
	fmt.Fprintf(os.Stderr, "project-room-migrate: %s: %v\n", what, err)
	os.Exit(1)
}

func run(ctx context.Context, work, res *sql.DB, matrixURL, matrixToken string, apply, createRooms bool, rep *report) error {
	projects, err := loadProjects(ctx, work)
	if err != nil {
		return err
	}
	tasks, err := loadTasks(ctx, work)
	if err != nil {
		return err
	}
	bindings, err := loadBindings(ctx, res)
	if err != nil {
		return err
	}
	rep.Projects, rep.Tasks, rep.Bindings = len(projects), len(tasks), len(bindings)
	bound := map[string]bindingRow{}
	for _, b := range bindings {
		bound[b.RoomID] = b
	}
	client := &matrixClient{base: strings.TrimRight(matrixURL, "/"), token: matrixToken, http: &http.Client{Timeout: 15 * time.Second}}
	metas := map[string]map[string]any{}
	roomKind := func(roomID string) string {
		if m, ok := metas[roomID]; ok {
			return metaString(m, "roomKind")
		}
		m, err := client.roomMeta(ctx, roomID)
		if err != nil {
			return ""
		}
		metas[roomID] = m
		return metaString(m, "roomKind")
	}
	isRuntime := func(kind string) bool {
		switch kind {
		case "direct_room", "team_room", "worker_room":
			return true
		}
		return false
	}
	// Valid primary per project (for is_primary decisions).
	primary := map[string]bool{}
	for _, b := range bindings {
		if !b.Invalidated && b.Role == "project" && b.IsPrimary {
			primary[b.ProjectUID] = true
		}
	}
	add := func(a action) { rep.Actions = append(rep.Actions, a) }
	for _, p := range projects {
		// Existing bindings are never trusted by their stored room_kind alone:
		// a row created before the validity columns defaults to project_room.
		// Read the actual Matrix room.meta and invalidate runtime rooms.
		hasValidPrimary := false
		for _, b := range bindings {
			if b.ProjectUID != p.UID || b.Invalidated || b.Role != "project" {
				continue
			}
			kind := roomKind(b.RoomID)
			if kind == "" && b.RoomKind != "" {
				kind = b.RoomKind
			}
			if isRuntime(kind) {
				add(action{Action: "invalidate", Entity: "project", EntityID: p.UID, RoomID: b.RoomID, Role: b.Role, RoomKind: kind, Reason: "runtime room cannot be a project room"})
				if apply {
					if err := invalidate(ctx, res, b.RoomID, p.UID, "runtime room cannot be a project room"); err != nil {
						return err
					}
				}
				b.Invalidated = true
				bound[b.RoomID] = b
				delete(primary, p.UID)
				continue
			}
			if b.IsPrimary {
				hasValidPrimary = true
			}
		}
		if hasValidPrimary {
			continue
		}
		candidate := metaString(p.Metadata, "project_room_id")
		if candidate == "" {
			candidate = metaString(p.Metadata, "room_id")
		}
		if candidate != "" {
			kind := roomKind(candidate)
			rep.RoomKinds[kind]++
			switch {
			case isRuntime(kind):
				if b, ok := bound[candidate]; ok && !b.Invalidated {
					add(action{Action: "invalidate", Entity: "project", EntityID: p.UID, RoomID: candidate, Role: b.Role, RoomKind: kind, Reason: "runtime room cannot be a project room"})
					if apply {
						if err := invalidate(ctx, res, candidate, p.UID, "runtime room cannot be a project room"); err != nil {
							return err
						}
					}
					delete(primary, p.UID)
				}
				add(action{Action: "report", Entity: "project", EntityID: p.UID, RoomID: candidate, RoomKind: kind, Reason: "legacy project_room_id is a runtime room; project needs a real project room"})
			case bound[candidate].RoomID != "":
				if b := bound[candidate]; b.ProjectUID != p.UID {
					add(action{Action: "conflict", Entity: "project", EntityID: p.UID, RoomID: candidate, Reason: "room already bound to another project"})
				}
			default:
				isPrimary := !primary[p.UID]
				add(action{Action: "bind", Entity: "project", EntityID: p.UID, RoomID: candidate, Role: "project", RoomKind: "project_room", Reason: "legacy project_room_id"})
				if apply {
					if err := bind(ctx, res, candidate, p.UID, "project", isPrimary, "legacy"); err != nil {
						return err
					}
					if isPrimary {
						primary[p.UID] = true
					}
				}
				continue
			}
		}
		// No usable legacy room. Only an active, non-standalone project is
		// eligible for the explicit create-room repair; cancelled probes and
		// standalone projects are intentionally room-less.
		if !createRooms || p.Status != "active" || p.Scope == "global" {
			if candidate == "" {
				add(action{Action: "report", Entity: "project", EntityID: p.UID, Reason: "no legacy project_room_id; project needs a room"})
			}
			continue
		}
		add(action{Action: "create_room", Entity: "project", EntityID: p.UID, RoomKind: "project_room", Reason: "active non-standalone project has no primary room"})
		if apply {
			roomID, err := client.createProjectRoom(ctx, p)
			if err != nil {
				return fmt.Errorf("create project room for %s: %w", p.UID, err)
			}
			if err := bind(ctx, res, roomID, p.UID, "project", true, "migration"); err != nil {
				return err
			}
			primary[p.UID] = true
			rep.CreatedRooms++
			rep.RoomKinds["project_room"]++
		}
	}
	for _, t := range tasks {
		if t.ProjectUID == "" || t.OriginRoomID == "" {
			continue
		}
		kind := roomKind(t.OriginRoomID)
		if isRuntime(kind) {
			continue
		}
		if b, ok := bound[t.OriginRoomID]; ok {
			if b.ProjectUID != t.ProjectUID {
				add(action{Action: "conflict", Entity: "task", EntityID: t.ID, RoomID: t.OriginRoomID, Reason: "task room already bound to another project"})
			}
			continue
		}
		add(action{Action: "bind", Entity: "task", EntityID: t.ID, RoomID: t.OriginRoomID, Role: "task", RoomKind: "task_room", Reason: "legacy task room"})
		if apply {
			if err := bind(ctx, res, t.OriginRoomID, t.ProjectUID, "task", false, "legacy"); err != nil {
				return err
			}
		}
	}
	// Orphan tasks: one legacy standalone project, then attach them.
	orphans := 0
	for _, t := range tasks {
		if t.ProjectUID == "" {
			orphans++
		}
	}
	rep.OrphanTasks = orphans
	if orphans > 0 {
		add(action{Action: "bind", Entity: "task", EntityID: "(orphan set)", Reason: fmt.Sprintf("%d project-less task(s) -> legacy standalone project", orphans)})
		if apply {
			uid, err := ensureLegacyStandalone(ctx, work)
			if err != nil {
				return err
			}
			if _, err := work.ExecContext(ctx, "UPDATE tasks SET project_uid = ? WHERE project_uid IS NULL", uid); err != nil {
				return fmt.Errorf("attach orphan tasks: %w", err)
			}
		}
	}
	// Enumerate every Matrix room for the non-destructive inventory; runtime
	// rooms (including zombie worker rooms) are reported, never deleted.
	rooms, err := client.listRooms(ctx)
	if err == nil {
		rep.Rooms = len(rooms)
		for _, roomID := range rooms {
			kind := roomKind(roomID)
			rep.RoomKinds[kind]++
			if b, ok := bound[roomID]; ok && !b.Invalidated {
				continue
			}
			if isRuntime(kind) {
				add(action{Action: "report", Entity: "room", EntityID: roomID, RoomKind: kind, Reason: "runtime/zombie room; kept, not bound to a project"})
			}
		}
	} else {
		add(action{Action: "report", Entity: "room", EntityID: "(enumeration failed)", Reason: err.Error()})
	}
	sort.SliceStable(rep.Actions, func(i, j int) bool {
		if rep.Actions[i].Action != rep.Actions[j].Action {
			return rep.Actions[i].Action < rep.Actions[j].Action
		}
		return rep.Actions[i].EntityID < rep.Actions[j].EntityID
	})
	return nil
}

type taskRow struct {
	ID, ProjectUID, OriginRoomID string
}

func loadProjects(ctx context.Context, work *sql.DB) ([]projectRow, error) {
	rows, err := work.QueryContext(ctx, "SELECT project_uid, project_key, name, owner_scope, status, COALESCE(metadata_json,'{}'), COALESCE(origin_room_id,'') FROM projects")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []projectRow
	for rows.Next() {
		var p projectRow
		var raw []byte
		if err := rows.Scan(&p.UID, &p.Key, &p.Name, &p.Scope, &p.Status, &raw, &p.OriginRoomID); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(raw, &p.Metadata)
		out = append(out, p)
	}
	return out, rows.Err()
}

func loadTasks(ctx context.Context, work *sql.DB) ([]taskRow, error) {
	rows, err := work.QueryContext(ctx, "SELECT id, COALESCE(project_uid,''), COALESCE(origin_room_id,'') FROM tasks")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []taskRow
	for rows.Next() {
		var t taskRow
		if err := rows.Scan(&t.ID, &t.ProjectUID, &t.OriginRoomID); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func loadBindings(ctx context.Context, res *sql.DB) ([]bindingRow, error) {
	rows, err := res.QueryContext(ctx, "SELECT room_id, project_uid, role, COALESCE(room_kind,''), is_primary, invalidated_at IS NOT NULL FROM project_rooms")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bindingRow
	for rows.Next() {
		var b bindingRow
		if err := rows.Scan(&b.RoomID, &b.ProjectUID, &b.Role, &b.RoomKind, &b.IsPrimary, &b.Invalidated); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func bind(ctx context.Context, res *sql.DB, roomID, projectUID, role string, primary bool, source string) error {
	_, err := res.ExecContext(ctx, "INSERT INTO project_rooms (room_id, project_uid, role, is_primary, room_kind, bound_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		roomID, projectUID, role, boolInt(primary), map[string]string{"project": "project_room", "task": "task_room"}[role], source, time.Now().UTC())
	return err
}

func invalidate(ctx context.Context, res *sql.DB, roomID, projectUID, reason string) error {
	_, err := res.ExecContext(ctx, "UPDATE project_rooms SET is_primary = 0, invalidated_at = ?, invalid_reason = ? WHERE room_id = ? AND project_uid = ?",
		time.Now().UTC(), reason, roomID, projectUID)
	return err
}

func ensureLegacyStandalone(ctx context.Context, work *sql.DB) (string, error) {
	var uid string
	err := work.QueryRowContext(ctx, "SELECT project_uid FROM projects WHERE owner_scope='global' AND project_key='standalone-legacy' LIMIT 1").Scan(&uid)
	if err == nil {
		return uid, nil
	}
	uid = task.NewID()
	now := time.Now().UTC()
	meta := `{"standalone":true,"project_type":"standalone","legacy_import":true}`
	_, err = work.ExecContext(ctx, `INSERT INTO projects (project_uid, project_key, owner_scope, name, status, owner_type, owner_id, created_at, updated_at, metadata_json) VALUES (?, 'standalone-legacy', 'global', 'Legacy standalone tasks', 'active', 'system', 'migration', ?, ?, ?)`, uid, now, now, meta)
	return uid, err
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func metaString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

type matrixClient struct {
	base, token string
	http        *http.Client
}

func (c *matrixClient) roomMeta(ctx context.Context, roomID string) (map[string]any, error) {
	if c.base == "" || c.token == "" {
		return nil, fmt.Errorf("matrix not configured")
	}
	u := c.base + "/_matrix/client/v3/rooms/" + url.PathEscape(roomID) + "/state/room.meta"
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return map[string]any{}, nil
	}
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("state %s: %s", resp.Status, string(body))
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// createProjectRoom creates the missing project-owned room for an active
// non-standalone legacy project. The room.meta identifies it before the
// binding is written; the admin token owner is the creator/member.
func (c *matrixClient) createProjectRoom(ctx context.Context, p projectRow) (string, error) {
	if c.base == "" || c.token == "" {
		return "", fmt.Errorf("matrix not configured")
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = p.Key
	}
	if len(name) > 80 {
		name = name[:80]
	}
	body, err := json.Marshal(map[string]any{
		"name":   "PROJECT: " + name,
		"topic":  "Project room for " + name,
		"preset": "trusted_private_chat",
		"initial_state": []map[string]any{{
			"type": "room.meta", "state_key": "",
			"content": map[string]any{
				"schemaVersion": 1, "roomKind": "project_room", "lifecycle": "persistent",
				"projectId": p.UID, "teamName": p.Scope, "createdBy": "project-room-migrate",
			},
		}},
	})
	if err != nil {
		return "", err
	}
	u := c.base + "/_matrix/client/v3/createRoom"
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return "", fmt.Errorf("createRoom %s: %s", resp.Status, string(raw))
	}
	var out struct {
		RoomID string `json:"room_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if !strings.HasPrefix(out.RoomID, "!") {
		return "", fmt.Errorf("createRoom returned no room_id")
	}
	return out.RoomID, nil
}

func (c *matrixClient) listRooms(ctx context.Context) ([]string, error) {
	if c.base == "" || c.token == "" {
		return nil, fmt.Errorf("matrix not configured")
	}
	u := c.base + "/_synapse/admin/v1/rooms?limit=1000"
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("rooms %s", resp.Status)
	}
	var body struct {
		Rooms []struct {
			RoomID string `json:"room_id"`
		} `json:"rooms"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(body.Rooms))
	for _, r := range body.Rooms {
		if strings.HasPrefix(r.RoomID, "!") {
			out = append(out, r.RoomID)
		}
	}
	return out, nil
}
