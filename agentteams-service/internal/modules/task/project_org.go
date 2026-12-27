package task

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	projectOrgOwnerType = "human"

	projectOrgSortRecent = "recent"
	projectOrgSortName   = "name"
	projectOrgSortCustom = "custom"

	projectOrgMaxGroups  = 500
	projectOrgMaxNameLen = 255
	projectOrgMaxIDLen   = 64
	projectOrgMaxRefs    = 5000
)

// ErrPreconditionRequired marks a project-org write whose If-Match header is
// absent: the endpoint never blind-writes a per-human document.
var ErrPreconditionRequired = errors.New("task: if-match is required")

// ProjectOrgConflictError marks a stale If-Match on a project-org write while
// carrying the current ETag the caller must refetch.
type ProjectOrgConflictError struct {
	CurrentETag string
}

func (e *ProjectOrgConflictError) Error() string {
	return "task: project org: version conflict (current etag " + e.CurrentETag + ")"
}

func (e *ProjectOrgConflictError) Unwrap() error { return ErrVersionConflict }

// ProjectOrgGroup is one user-defined project group.
type ProjectOrgGroup struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Pinned    bool   `json:"pinned"`
	SortOrder int64  `json:"sort_order"`
}

// ProjectOrgView is the complete per-human project organization document.
// Assignments values are a group id or "" for an explicit ungrouped choice.
// GroupOrders keys are group ids or the pseudo buckets __src:* / __none__.
type ProjectOrgView struct {
	Version     int64               `json:"version"`
	ETag        string              `json:"etag"`
	Groups      []ProjectOrgGroup   `json:"groups"`
	Assignments map[string]string   `json:"assignments"`
	Archived    []string            `json:"archived"`
	Sort        string              `json:"sort"`
	CustomOrder []string            `json:"custom_order"`
	GroupOrders map[string][]string `json:"group_orders"`
}

// ProjectOrgUpdate is the full-replace body of PUT /project-org. Version and
// ETag are deliberately absent: version comes from the locked state row.
type ProjectOrgUpdate struct {
	Groups      []ProjectOrgGroup   `json:"groups"`
	Assignments map[string]string   `json:"assignments"`
	Archived    []string            `json:"archived"`
	Sort        string              `json:"sort"`
	CustomOrder []string            `json:"custom_order"`
	GroupOrders map[string][]string `json:"group_orders"`
}

func projectOrgETag(version int64) string {
	return fmt.Sprintf("org-%d", version)
}

func normalizeProjectOrgETag(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "W/")
	return strings.Trim(v, `"`)
}

func projectOrgETagMatches(header, current string) bool {
	return normalizeProjectOrgETag(header) == normalizeProjectOrgETag(current)
}

// ResolveProjectOrgOwner derives the owner strictly from the signed claims:
// a human actor, or a privileged human admin (system actor carrying the L1
// human attestation). The actor id is canonicalized through the resources
// Human projection to the stable human_uid, falling back to the claim id when
// the projection has no row or is unavailable.
func (s *Store) ResolveProjectOrgOwner(ctx context.Context, a Actor) (string, error) {
	if a.Type != "human" && !(a.Type == "system" && a.Human) {
		return "", ErrForbidden
	}
	id := strings.TrimSpace(a.ID)
	if id == "" {
		return "", ErrForbidden
	}
	if s == nil || s.Res == nil {
		return id, nil
	}
	var uid, username sql.NullString
	err := s.Res.QueryRowContext(ctx,
		"SELECT human_uid, username FROM humans WHERE human_uid = ? OR username = ? LIMIT 1",
		id, id).Scan(&uid, &username)
	if err != nil {
		return id, nil
	}
	if v := strings.TrimSpace(uid.String); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(username.String); v != "" {
		return v, nil
	}
	return id, nil
}

// VisibleProjectUIDsForCaller returns every project the caller may see: all
// projects for the system admin, otherwise the union of direct
// project_members rows (human username/human_uid aliases expanded) and
// project_teams grants (team uid/slug aliases expanded). It deliberately has
// no status/limit filter so project-org filtering never drops visible
// projects.
func (s *Store) VisibleProjectUIDsForCaller(ctx context.Context, c Caller) (map[string]bool, error) {
	out := map[string]bool{}
	if s == nil || s.DB == nil {
		return nil, fmt.Errorf("task: project org visibility: store unavailable")
	}
	if c.IsAdmin() {
		rows, err := s.DB.QueryContext(ctx, "SELECT project_uid FROM projects")
		if err != nil {
			return nil, fmt.Errorf("task: project org visibility: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				return nil, err
			}
			out[uid] = true
		}
		return out, rows.Err()
	}
	var memberIDs []string
	if strings.TrimSpace(c.ActorID) != "" {
		memberIDs = s.expandHumanAliases(ctx, []string{c.ActorID})
	}
	var teamIDs []string
	seenTeams := map[string]bool{}
	for _, ref := range c.teamRefs() {
		for _, team := range s.expandTeamRefs(ctx, ref) {
			if team != "" && !seenTeams[team] {
				seenTeams[team] = true
				teamIDs = append(teamIDs, team)
			}
		}
	}
	if len(memberIDs) == 0 && len(teamIDs) == 0 {
		return out, nil
	}
	var clauses []string
	args := []any{}
	if len(memberIDs) > 0 {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM project_members m WHERE m.project_uid = projects.project_uid AND m.principal_uid IN ("+sqlPlaceholders(len(memberIDs))+"))")
		for _, id := range memberIDs {
			args = append(args, id)
		}
	}
	if len(teamIDs) > 0 {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM project_teams t WHERE t.project_uid = projects.project_uid AND t.team_uid IN ("+sqlPlaceholders(len(teamIDs))+"))")
		for _, team := range teamIDs {
			args = append(args, team)
		}
	}
	q := "SELECT project_uid FROM projects WHERE " + strings.Join(clauses, " OR ")
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("task: project org visibility: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out[uid] = true
	}
	return out, rows.Err()
}

func validProjectOrgProjectUID(uid string) bool {
	if strings.TrimSpace(uid) == "" || !validProjectUID(uid) {
		return false
	}
	if uid == "__none__" || strings.HasPrefix(uid, "__src:") {
		return false
	}
	return true
}

func validProjectOrgGroupID(id string) bool {
	return strings.TrimSpace(id) != "" && utf8.RuneCountInString(id) <= projectOrgMaxIDLen
}

func normalizeProjectOrgUpdate(upd *ProjectOrgUpdate) error {
	if len(upd.Groups) > projectOrgMaxGroups {
		return invalidRequest(fmt.Sprintf("task: project org: too many groups (max %d)", projectOrgMaxGroups))
	}
	seenIDs := map[string]bool{}
	seenNames := map[string]bool{}
	groups := make([]ProjectOrgGroup, 0, len(upd.Groups))
	for _, g := range upd.Groups {
		id := strings.TrimSpace(g.ID)
		if id == "" || utf8.RuneCountInString(id) > projectOrgMaxIDLen {
			return invalidRequest(fmt.Sprintf("task: project org: group id must be 1-%d characters", projectOrgMaxIDLen))
		}
		if seenIDs[id] {
			return invalidRequest("task: project org: duplicate group id")
		}
		if strings.TrimSpace(g.Name) == "" {
			return invalidRequest("task: project org: group name is required")
		}
		if utf8.RuneCountInString(g.Name) > projectOrgMaxNameLen {
			return invalidRequest(fmt.Sprintf("task: project org: group name must be at most %d characters", projectOrgMaxNameLen))
		}
		nameKey := strings.ToLower(strings.TrimSpace(g.Name))
		if seenNames[nameKey] {
			return invalidRequest("task: project org: duplicate group name")
		}
		seenIDs[id] = true
		seenNames[nameKey] = true
		g.ID = id
		groups = append(groups, g)
	}
	upd.Groups = groups
	if upd.Sort == "" {
		upd.Sort = projectOrgSortRecent
	}
	switch upd.Sort {
	case projectOrgSortRecent, projectOrgSortName, projectOrgSortCustom:
	default:
		return invalidRequest("task: project org: sort must be recent, name or custom")
	}
	if upd.Assignments == nil {
		upd.Assignments = map[string]string{}
	}
	if upd.Archived == nil {
		upd.Archived = []string{}
	}
	if upd.CustomOrder == nil {
		upd.CustomOrder = []string{}
	}
	if upd.GroupOrders == nil {
		upd.GroupOrders = map[string][]string{}
	}
	refs := 0
	for uid, groupID := range upd.Assignments {
		if !validProjectOrgProjectUID(uid) {
			return invalidRequest("task: project org: invalid project uid in assignments")
		}
		if groupID != "" && !validProjectOrgGroupID(groupID) {
			return invalidRequest(fmt.Sprintf("task: project org: assignment group id must be 1-%d characters", projectOrgMaxIDLen))
		}
		refs++
	}
	for _, uid := range upd.Archived {
		if !validProjectOrgProjectUID(uid) {
			return invalidRequest("task: project org: invalid project uid in archived")
		}
		refs++
	}
	for _, uid := range upd.CustomOrder {
		if !validProjectOrgProjectUID(uid) {
			return invalidRequest("task: project org: invalid project uid in custom_order")
		}
		refs++
	}
	for key, list := range upd.GroupOrders {
		if strings.TrimSpace(key) == "" || utf8.RuneCountInString(key) > projectOrgMaxIDLen {
			return invalidRequest(fmt.Sprintf("task: project org: group_orders key must be 1-%d characters", projectOrgMaxIDLen))
		}
		for _, uid := range list {
			if !validProjectOrgProjectUID(uid) {
				return invalidRequest("task: project org: invalid project uid in group_orders")
			}
			refs++
		}
	}
	if refs > projectOrgMaxRefs {
		return invalidRequest(fmt.Sprintf("task: project org: too many project references (max %d)", projectOrgMaxRefs))
	}
	return nil
}

func checkProjectOrgVisibility(upd ProjectOrgUpdate, visible map[string]bool) error {
	for uid := range upd.Assignments {
		if !visible[uid] {
			return ErrACLHidden
		}
	}
	for _, uid := range upd.Archived {
		if !visible[uid] {
			return ErrACLHidden
		}
	}
	for _, uid := range upd.CustomOrder {
		if !visible[uid] {
			return ErrACLHidden
		}
	}
	for _, list := range upd.GroupOrders {
		for _, uid := range list {
			if !visible[uid] {
				return ErrACLHidden
			}
		}
	}
	return nil
}

// filterProjectOrgView drops project references the caller cannot see while
// keeping every group and every group_orders bucket key (the pseudo buckets
// included) even when the bucket becomes empty.
func filterProjectOrgView(doc *ProjectOrgView, visible map[string]bool) {
	if doc == nil {
		return
	}
	if doc.Assignments == nil {
		doc.Assignments = map[string]string{}
	}
	for uid := range doc.Assignments {
		if !visible[uid] {
			delete(doc.Assignments, uid)
		}
	}
	if doc.Archived == nil {
		doc.Archived = []string{}
	}
	archived := make([]string, 0, len(doc.Archived))
	for _, uid := range doc.Archived {
		if visible[uid] {
			archived = append(archived, uid)
		}
	}
	doc.Archived = archived
	if doc.CustomOrder == nil {
		doc.CustomOrder = []string{}
	}
	custom := make([]string, 0, len(doc.CustomOrder))
	for _, uid := range doc.CustomOrder {
		if visible[uid] {
			custom = append(custom, uid)
		}
	}
	doc.CustomOrder = custom
	if doc.GroupOrders == nil {
		doc.GroupOrders = map[string][]string{}
	}
	for key, list := range doc.GroupOrders {
		filtered := make([]string, 0, len(list))
		for _, uid := range list {
			if visible[uid] {
				filtered = append(filtered, uid)
			}
		}
		doc.GroupOrders[key] = filtered
	}
}

func canonicalProjectOrgGroups(groups []ProjectOrgGroup) []ProjectOrgGroup {
	out := append([]ProjectOrgGroup{}, groups...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// GetProjectOrg reads the caller's project organization document, filtered to
// the projects visible to that caller. A missing state row is the empty
// version-0 document.
func (s *Store) GetProjectOrg(ctx context.Context, ownerID string, c Caller) (*ProjectOrgView, error) {
	if s == nil || s.DB == nil {
		return nil, fmt.Errorf("task: project org: store unavailable")
	}
	ownerID = strings.TrimSpace(ownerID)
	if ownerID == "" {
		return nil, invalidRequest("task: project org: owner is required")
	}
	doc := &ProjectOrgView{
		Version:     0,
		ETag:        projectOrgETag(0),
		Groups:      []ProjectOrgGroup{},
		Assignments: map[string]string{},
		Archived:    []string{},
		Sort:        projectOrgSortRecent,
		CustomOrder: []string{},
		GroupOrders: map[string][]string{},
	}
	var customRaw, groupRaw []byte
	err := s.DB.QueryRowContext(ctx,
		"SELECT version, sort_mode, custom_order_json, group_orders_json FROM project_org_state WHERE owner_type = ? AND owner_id = ?",
		projectOrgOwnerType, ownerID).Scan(&doc.Version, &doc.Sort, &customRaw, &groupRaw)
	switch {
	case err == nil:
		doc.ETag = projectOrgETag(doc.Version)
		if doc.Sort == "" {
			doc.Sort = projectOrgSortRecent
		}
		if len(customRaw) > 0 {
			if err := json.Unmarshal(customRaw, &doc.CustomOrder); err != nil {
				return nil, fmt.Errorf("task: project org: parse custom_order: %w", err)
			}
		}
		if len(groupRaw) > 0 {
			if err := json.Unmarshal(groupRaw, &doc.GroupOrders); err != nil {
				return nil, fmt.Errorf("task: project org: parse group_orders: %w", err)
			}
		}
	case errors.Is(err, sql.ErrNoRows):
	default:
		return nil, fmt.Errorf("task: project org: get state: %w", err)
	}
	if doc.CustomOrder == nil {
		doc.CustomOrder = []string{}
	}
	if doc.GroupOrders == nil {
		doc.GroupOrders = map[string][]string{}
	}
	rows, err := s.DB.QueryContext(ctx,
		"SELECT group_id, name, pinned, sort_order FROM project_org_groups WHERE owner_type = ? AND owner_id = ? ORDER BY sort_order, group_id",
		projectOrgOwnerType, ownerID)
	if err != nil {
		return nil, fmt.Errorf("task: project org: list groups: %w", err)
	}
	for rows.Next() {
		var g ProjectOrgGroup
		var pinned int
		if err := rows.Scan(&g.ID, &g.Name, &pinned, &g.SortOrder); err != nil {
			rows.Close()
			return nil, err
		}
		g.Pinned = pinned != 0
		doc.Groups = append(doc.Groups, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = s.DB.QueryContext(ctx,
		"SELECT project_uid, group_override, group_id, archived FROM project_org_items WHERE owner_type = ? AND owner_id = ? ORDER BY project_uid",
		projectOrgOwnerType, ownerID)
	if err != nil {
		return nil, fmt.Errorf("task: project org: list items: %w", err)
	}
	for rows.Next() {
		var uid string
		var override, archived int
		var groupID sql.NullString
		if err := rows.Scan(&uid, &override, &groupID, &archived); err != nil {
			rows.Close()
			return nil, err
		}
		if override != 0 {
			if groupID.Valid && groupID.String != "" {
				doc.Assignments[uid] = groupID.String
			} else {
				doc.Assignments[uid] = ""
			}
		}
		if archived != 0 {
			doc.Archived = append(doc.Archived, uid)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	visible, err := s.VisibleProjectUIDsForCaller(ctx, c)
	if err != nil {
		return nil, err
	}
	filterProjectOrgView(doc, visible)
	return doc, nil
}

type projectOrgItemRow struct {
	projectUID string
	override   bool
	groupID    sql.NullString
	archived   bool
}

// PutProjectOrg applies a full replace under an If-Match ETag. The state row
// is created (version 0) and locked FOR UPDATE, the ETag is compared, every
// referenced project must be visible to the caller, and the version, groups
// and items are replaced in the same transaction.
func (s *Store) PutProjectOrg(ctx context.Context, ownerID string, upd ProjectOrgUpdate, expectedETag string, c Caller) (*ProjectOrgView, error) {
	if err := normalizeProjectOrgUpdate(&upd); err != nil {
		return nil, err
	}
	if s == nil || s.DB == nil {
		return nil, fmt.Errorf("task: project org: store unavailable")
	}
	ownerID = strings.TrimSpace(ownerID)
	if ownerID == "" {
		return nil, invalidRequest("task: project org: owner is required")
	}
	if strings.TrimSpace(expectedETag) == "" {
		return nil, ErrPreconditionRequired
	}
	now := s.now()
	var result *ProjectOrgView
	var visible map[string]bool
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"INSERT IGNORE INTO project_org_state (owner_type, owner_id, version, sort_mode, custom_order_json, group_orders_json, created_at, updated_at) VALUES (?, ?, 0, ?, NULL, NULL, ?, ?)",
			projectOrgOwnerType, ownerID, projectOrgSortRecent, now, now); err != nil {
			return fmt.Errorf("task: project org: ensure state: %w", err)
		}
		var currentVersion int64
		if err := tx.QueryRowContext(ctx,
			"SELECT version FROM project_org_state WHERE owner_type = ? AND owner_id = ? FOR UPDATE",
			projectOrgOwnerType, ownerID).Scan(&currentVersion); err != nil {
			return fmt.Errorf("task: project org: lock state: %w", err)
		}
		currentETag := projectOrgETag(currentVersion)
		if !projectOrgETagMatches(expectedETag, currentETag) {
			return &ProjectOrgConflictError{CurrentETag: currentETag}
		}
		var visErr error
		visible, visErr = s.VisibleProjectUIDsForCaller(ctx, c)
		if visErr != nil {
			return visErr
		}
		if err := checkProjectOrgVisibility(upd, visible); err != nil {
			return err
		}
		newVersion := currentVersion + 1
		customJSON, err := json.Marshal(upd.CustomOrder)
		if err != nil {
			return fmt.Errorf("task: project org: encode custom_order: %w", err)
		}
		groupOrdersJSON, err := json.Marshal(upd.GroupOrders)
		if err != nil {
			return fmt.Errorf("task: project org: encode group_orders: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE project_org_state SET version = ?, sort_mode = ?, custom_order_json = ?, group_orders_json = ?, updated_at = ? WHERE owner_type = ? AND owner_id = ?",
			newVersion, upd.Sort, string(customJSON), string(groupOrdersJSON), now, projectOrgOwnerType, ownerID); err != nil {
			return fmt.Errorf("task: project org: update state: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM project_org_groups WHERE owner_type = ? AND owner_id = ?", projectOrgOwnerType, ownerID); err != nil {
			return fmt.Errorf("task: project org: clear groups: %w", err)
		}
		for _, g := range upd.Groups {
			pinned := 0
			if g.Pinned {
				pinned = 1
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO project_org_groups (owner_type, owner_id, group_id, name, pinned, sort_order, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
				projectOrgOwnerType, ownerID, g.ID, g.Name, pinned, g.SortOrder, now, now); err != nil {
				if strings.Contains(err.Error(), "Duplicate entry") {
					return invalidRequest("task: project org: duplicate group name or id")
				}
				return fmt.Errorf("task: project org: insert group %q: %w", g.ID, err)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM project_org_items WHERE owner_type = ? AND owner_id = ?", projectOrgOwnerType, ownerID); err != nil {
			return fmt.Errorf("task: project org: clear items: %w", err)
		}
		items := map[string]*projectOrgItemRow{}
		item := func(uid string) *projectOrgItemRow {
			row, ok := items[uid]
			if !ok {
				row = &projectOrgItemRow{projectUID: uid}
				items[uid] = row
			}
			return row
		}
		for uid, groupID := range upd.Assignments {
			row := item(uid)
			row.override = true
			if groupID != "" {
				row.groupID = sql.NullString{String: groupID, Valid: true}
			}
		}
		for _, uid := range upd.Archived {
			item(uid).archived = true
		}
		itemUIDs := make([]string, 0, len(items))
		for uid := range items {
			itemUIDs = append(itemUIDs, uid)
		}
		sort.Strings(itemUIDs)
		for _, uid := range itemUIDs {
			row := items[uid]
			override, archived := 0, 0
			if row.override {
				override = 1
			}
			if row.archived {
				archived = 1
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO project_org_items (owner_type, owner_id, project_uid, group_override, group_id, archived, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
				projectOrgOwnerType, ownerID, uid, override, row.groupID, archived, now, now); err != nil {
				return fmt.Errorf("task: project org: insert item %q: %w", uid, err)
			}
		}
		result = projectOrgViewFromUpdate(upd, newVersion)
		return nil
	})
	if err != nil {
		return nil, err
	}
	filterProjectOrgView(result, visible)
	return result, nil
}

func projectOrgViewFromUpdate(upd ProjectOrgUpdate, version int64) *ProjectOrgView {
	doc := &ProjectOrgView{
		Version:     version,
		ETag:        projectOrgETag(version),
		Groups:      canonicalProjectOrgGroups(upd.Groups),
		Assignments: map[string]string{},
		Archived:    []string{},
		Sort:        upd.Sort,
		CustomOrder: append([]string{}, upd.CustomOrder...),
		GroupOrders: map[string][]string{},
	}
	for uid, groupID := range upd.Assignments {
		doc.Assignments[uid] = groupID
	}
	seen := map[string]bool{}
	archived := make([]string, 0, len(upd.Archived))
	for _, uid := range upd.Archived {
		if !seen[uid] {
			seen[uid] = true
			archived = append(archived, uid)
		}
	}
	sort.Strings(archived)
	doc.Archived = archived
	for key, list := range upd.GroupOrders {
		doc.GroupOrders[key] = append([]string{}, list...)
	}
	return doc
}
