package task

// R3-1 loop pause compatibility: project-meta loop.pause_sources.
//
// Loop pause/resume authority moved to the work.loops row (pause_sources_json,
// handler_loops.go -> Store.LoopAction). The file-backed TeamHarness plan and
// the legacy controller reader still gate dispatch on the project document's
// `loop.pause_sources` (the #1402 contract: pause sources accumulate and a
// non-empty set vetoes dispatch). To keep that contract observable without a
// second authority, every loop pause/resume mirrors the persisted loop source
// set into the owning project's meta document (projects.metadata_json loop
// block) inside the same transaction as the loop row update.
//
// The mirror is deliberately narrow:
//   - it only touches an EXISTING loop object in the project document; a
//     project without a loop record has nothing on the execution side to
//     gate, so it is left byte-identical (the controller handler's
//     "no loop record -> nothing to gate" semantics);
//   - pause_sources is normalized exactly like the controller reader
//     (lowercase + trim + dedupe + sort), so both readers agree;
//   - the legacy paused_by_project flag travels with the project source in
//     the same document write and can never drift from the source set;
//   - unrelated fields of the loop block (goal, tasks, history, and any
//     unmodeled key) and every other metadata key are preserved.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	loopPauseMetaSelectSQL = "SELECT COALESCE(metadata_json, '{}') FROM projects WHERE project_uid = ? FOR UPDATE"
	loopPauseMetaUpdateSQL = "UPDATE projects SET metadata_json = ?, version = version + 1, updated_at = ? WHERE project_uid = ?"
)

// normalizeLoopPauseSources canonicalizes a pause-source list the same way the
// controller's parsePauseSourcesMeta does (lowercase, trimmed, deduped,
// sorted), so the project document and the loop row cannot disagree on
// whitespace/casing alone.
func normalizeLoopPauseSources(sources []string) []string {
	out := make([]string, 0, len(sources))
	seen := map[string]bool{}
	for _, raw := range sources {
		source := strings.ToLower(strings.TrimSpace(raw))
		if source == "" || seen[source] {
			continue
		}
		seen[source] = true
		out = append(out, source)
	}
	sort.Strings(out)
	return out
}

// loopPauseMetaDocument mirrors one loop pause/resume into a project meta
// document. It returns the original bytes and changed=false when the document
// has no loop object or already carries the requested state, so a no-op action
// never bumps the project version (and therefore never invalidates a
// concurrent meta commit's ETag for nothing).
func loopPauseMetaDocument(raw []byte, sources []string, source string, set bool) (updated []byte, changed bool, err error) {
	meta := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return raw, false, fmt.Errorf("task: loop pause project meta decode: %w", err)
		}
	}
	loopRaw, exists := meta["loop"]
	if !exists {
		return raw, false, nil
	}
	loop, ok := loopRaw.(map[string]any)
	if !ok || loop == nil {
		return raw, false, nil
	}

	want := normalizeLoopPauseSources(sources)
	beforeRaw, _ := loop["pause_sources"].([]any)
	before := make([]string, 0, len(beforeRaw))
	for _, item := range beforeRaw {
		if s, ok := item.(string); ok {
			before = append(before, s)
		}
	}
	before = normalizeLoopPauseSources(before)
	flagChanged := false
	if source == "project" {
		beforeFlag, _ := loop["paused_by_project"].(bool)
		flagChanged = beforeFlag != set
	}
	if slicesEqual(before, want) && !flagChanged {
		return raw, false, nil
	}
	loop["pause_sources"] = want
	if source == "project" {
		loop["paused_by_project"] = set
	}
	meta["loop"] = loop
	out, merr := json.Marshal(meta)
	if merr != nil {
		return raw, false, fmt.Errorf("task: loop pause project meta encode: %w", merr)
	}
	return out, true, nil
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// mirrorLoopPauseToProjectMeta writes the loop pause state into the owning
// project's meta document inside the loop-action transaction. A missing
// project row (or one without a loop block) is a legitimate no-op, never an
// error; an unreadable/corrupt document aborts the action so the two stores
// cannot silently diverge.
func mirrorLoopPauseToProjectMeta(ctx context.Context, tx *sql.Tx, projectUID string, sources []string, source string, set bool, now time.Time) error {
	if strings.TrimSpace(projectUID) == "" {
		return nil
	}
	var raw []byte
	err := tx.QueryRowContext(ctx, loopPauseMetaSelectSQL, projectUID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("task: loop pause project meta read %q: %w", projectUID, err)
	}
	updated, changed, err := loopPauseMetaDocument(raw, sources, source, set)
	if err != nil || !changed {
		return err
	}
	if _, err := tx.ExecContext(ctx, loopPauseMetaUpdateSQL, string(updated), now.UTC(), projectUID); err != nil {
		return fmt.Errorf("task: loop pause project meta mirror %q: %w", projectUID, err)
	}
	return nil
}
