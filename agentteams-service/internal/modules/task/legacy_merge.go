package task

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Legacy corpus merge (design 28 §5.4): the real Node1 export has global and
// team copies of the same entities (12 project ids, 15 task ids) written by
// two different writers with different field coverage. The naive per-file
// import cannot represent that; this file groups the copies, applies the
// documented field-merge rules and produces one merged meta per project plus
// provenance for the reconciliation report.

// CorpPathKind classifies one corpus meta.json by its path.
type CorpPathKind string

const (
	CorpProjectTeam   CorpPathKind = "project-team"
	CorpProjectGlobal CorpPathKind = "project-global"
	CorpTaskTeam      CorpPathKind = "task-team"
	CorpTaskGlobal    CorpPathKind = "task-global"
	CorpCrossProject  CorpPathKind = "cross-project"
	CorpNestedPath    CorpPathKind = "nested"
)

// ClassifyCorpPath maps a repo-relative corpus path to its kind.
func ClassifyCorpPath(rel string) CorpPathKind {
	rel = filepath.ToSlash(rel)
	switch {
	case strings.HasPrefix(rel, "shared/cross-projects/"), strings.Contains(rel, "/shared/cross-projects/"):
		return CorpCrossProject
	case strings.HasPrefix(rel, "teams/") && strings.Contains(rel, "/shared/projects/"):
		return CorpProjectTeam
	case strings.HasPrefix(rel, "teams/") && strings.Contains(rel, "/shared/tasks/"):
		return CorpTaskTeam
	case strings.HasPrefix(rel, "shared/projects/"):
		return CorpProjectGlobal
	case strings.HasPrefix(rel, "shared/tasks/"):
		return CorpTaskGlobal
	default:
		return CorpNestedPath
	}
}

// CorpusFile is one decoded corpus meta.json.
type CorpusFile struct {
	Rel  string
	Kind CorpPathKind
	Team string // team directory for team-scoped files
	Meta map[string]any
}

// LegacyProjectImage is one project entity with all its corpus copies.
type LegacyProjectImage struct {
	ProjectID string
	DirName   string
	TeamID    string
	Files     []CorpusFile // team/global/cross copies, team first
	Merged    map[string]any
	Conflicts []string
}

// CorpusReport is the discovery/merge summary (drives FACTS/942-CORPUS.md).
type CorpusReport struct {
	Files              int      "json:\"files\""
	InvalidJSON        []string "json:\"invalid_json,omitempty\""
	ProjectImages      int      "json:\"project_images\""
	DuplicatedProjects int      "json:\"duplicated_project_ids\""
	TaskImages         int      "json:\"task_images\""
	DuplicatedTasks    int      "json:\"duplicated_task_ids\""
	MergedTasks        int      "json:\"merged_tasks\""
	MissingProjectMeta []string "json:\"missing_project_metas,omitempty\""
	MissingTaskMeta    []string "json:\"missing_task_metas,omitempty\""
	CrossProjectFiles  int      "json:\"cross_project_files\""
	NestedFiles        int      "json:\"nested_files\""
	OrphanStubProjects int      "json:\"orphan_stub_projects\""
}

type corpusTask struct {
	TaskID    string
	ProjectID string
	Sources   []CorpusFile
	Merged    map[string]any
}

// LoadLegacyCorpus walks a corpus tree, decodes every meta.json, groups the
// project copies by legacy project id and the task copies by task id, and
// returns the merged images (design 28 §5.4) plus a report.
func LoadLegacyCorpus(root string) (*CorpusReport, []*LegacyProjectImage, error) {
	rep := &CorpusReport{}
	var files []CorpusFile
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || info.Name() != "meta.json" {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		rep.Files++
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		var meta map[string]any
		if jsonErr := json.Unmarshal(raw, &meta); jsonErr != nil {
			rep.InvalidJSON = append(rep.InvalidJSON, rel)
			return nil
		}
		kind := ClassifyCorpPath(rel)
		switch kind {
		case CorpCrossProject:
			rep.CrossProjectFiles++
		case CorpNestedPath:
			rep.NestedFiles++
		}
		files = append(files, CorpusFile{Rel: rel, Kind: kind, Team: corpusTeam(rel), Meta: meta})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	rep.MissingProjectMeta = corpusMissingDirs(root, "projects")
	rep.MissingTaskMeta = corpusMissingDirs(root, "tasks")

	images := map[string]*LegacyProjectImage{}
	for _, f := range files {
		switch f.Kind {
		case CorpProjectTeam, CorpProjectGlobal, CorpCrossProject:
		default:
			continue
		}
		pid := legacyMetaString(f.Meta, "project_id")
		if pid == "" {
			pid = legacyMetaString(f.Meta, "projectId")
		}
		if pid == "" {
			pid = corpusDirName(f.Rel)
		}
		img := images[pid]
		if img == nil {
			img = &LegacyProjectImage{ProjectID: pid, DirName: corpusDirName(f.Rel), TeamID: f.Team}
			images[pid] = img
		}
		if f.Kind == CorpProjectTeam {
			img.TeamID = f.Team
			img.Files = append([]CorpusFile{f}, img.Files...)
		} else {
			img.Files = append(img.Files, f)
		}
	}
	tasks := map[string]*corpusTask{}
	for _, f := range files {
		switch f.Kind {
		case CorpTaskTeam, CorpTaskGlobal:
		default:
			continue
		}
		tid := legacyMetaString(f.Meta, "task_id")
		if tid == "" {
			tid = legacyMetaString(f.Meta, "taskId")
		}
		if tid == "" {
			continue
		}
		t := tasks[tid]
		if t == nil {
			t = &corpusTask{TaskID: tid}
			tasks[tid] = t
		}
		if f.Kind == CorpTaskTeam {
			t.Sources = append([]CorpusFile{f}, t.Sources...)
		} else {
			t.Sources = append(t.Sources, f)
		}
		pid := legacyMetaString(f.Meta, "project_id")
		if pid == "" {
			pid = legacyMetaString(f.Meta, "projectId")
		}
		if pid != "" && t.ProjectID == "" {
			t.ProjectID = pid
		}
	}
	for _, img := range images {
		if len(img.Files) > 1 {
			rep.DuplicatedProjects++
		}
		img.Merged, img.Conflicts = mergeLegacyProject(img)
	}
	for _, t := range tasks {
		if len(t.Sources) > 1 {
			rep.DuplicatedTasks++
		}
		t.Merged = mergeLegacyTask(t)
	}
	// Design 28 §7.2: a task must have a project; tasks whose project image
	// is missing get a global stub project (one stub per missing id, plus one
	// shared stub for project-less task-only images).
	const orphanStubProjectID = "legacy-orphan-tasks"
	stubs := map[string]*LegacyProjectImage{}
	for _, t := range tasks {
		if t.ProjectID != "" {
			if _, ok := images[t.ProjectID]; ok {
				continue
			}
		} else {
			t.ProjectID = orphanStubProjectID
		}
		img := stubs[t.ProjectID]
		if img == nil {
			img = &LegacyProjectImage{
				ProjectID: t.ProjectID,
				DirName:   t.ProjectID,
				Merged: map[string]any{
					"project_id":     t.ProjectID,
					"title":          t.ProjectID + " (legacy orphan stub)",
					"status":         "active",
					"legacy_sources": []any{map[string]any{"path": "(stub for tasks without a project image)", "source": "stub"}},
				},
			}
			stubs[t.ProjectID] = img
			images[t.ProjectID] = img
		}
	}
	rep.OrphanStubProjects = len(stubs)

	ids := make([]string, 0, len(images))
	for id := range images {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		attachMergedTasks(images[id], tasks)
	}
	rep.ProjectImages = len(images)
	rep.TaskImages = len(tasks)
	rep.MergedTasks = len(tasks)
	out := make([]*LegacyProjectImage, 0, len(ids))
	for _, id := range ids {
		out = append(out, images[id])
	}
	return rep, out, nil
}

func corpusTeam(rel string) string {
	parts := strings.Split(rel, "/")
	if len(parts) >= 2 && parts[0] == "teams" {
		return parts[1]
	}
	return ""
}

func corpusDirName(rel string) string {
	dir := filepath.Dir(rel)
	return filepath.Base(filepath.ToSlash(dir))
}

// corpusMissingDirs lists entity dirs under */shared/projects|tasks without a
// direct meta.json (design 28 §6.1).
func corpusMissingDirs(root, section string) []string {
	var out []string
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || !info.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		parts := strings.Split(rel, "/")
		for i, part := range parts {
			if part != section || i+2 != len(parts) {
				continue
			}
			if _, statErr := os.Stat(filepath.Join(path, "meta.json")); statErr != nil {
				out = append(out, rel)
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// legacyMetaString reads a string field, tolerating camelCase variants.
func legacyMetaString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	if v, ok := meta[key]; ok {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// mergeLegacyProject applies design 28 §5.4 rules: team copy primary, global
// fills the fields the team writer does not produce, explicit §5.3 status
// table wins over both, timestamps min/max, provenance recorded.
func mergeLegacyProject(img *LegacyProjectImage) (map[string]any, []string) {
	var team, global map[string]any
	for _, f := range img.Files {
		switch f.Kind {
		case CorpProjectTeam:
			if team == nil {
				team = f.Meta
			}
		case CorpProjectGlobal:
			if global == nil {
				global = f.Meta
			}
		}
	}
	merged := map[string]any{}
	if global != nil {
		for k, v := range global {
			merged[k] = v
		}
	}
	if team != nil {
		for k, v := range team {
			merged[k] = v
		}
	}
	merged["project_id"] = img.ProjectID
	for _, key := range []string{"source", "requester", "team_id", "plan_type", "parent_task_id"} {
		if team != nil {
			if v, ok := team[key]; ok && !isEmptyLegacy(v) {
				merged[key] = v
				continue
			}
		}
		if global != nil {
			if v, ok := global[key]; ok && !isEmptyLegacy(v) {
				merged[key] = v
			}
		}
	}
	for _, key := range []string{"project_room_id", "room_id", "workers", "confirmed_at", "executor"} {
		if global != nil {
			if v, ok := global[key]; ok && !isEmptyLegacy(v) {
				merged[key] = v
				continue
			}
		}
		if team != nil {
			if v, ok := team[key]; ok && !isEmptyLegacy(v) {
				merged[key] = v
			}
		}
	}
	if v := earliestLegacyTime(global, team, "created_at"); v != "" {
		merged["created_at"] = v
	}
	if v := latestLegacyTime(global, team, "updated_at"); v != "" {
		merged["updated_at"] = v
	}
	if v := latestLegacyTime(global, team, "completed_at"); v != "" {
		merged["completed_at"] = v
	} else {
		delete(merged, "completed_at")
	}
	var conflicts []string
	if status, ok := legacyProjectStatusOverride[img.ProjectID]; ok {
		merged["status"] = status
		conflicts = append(conflicts, "status -> "+status+" (design 28 §5.3 explicit table)")
	} else if team != nil {
		if v, ok := team["status"]; ok && !isEmptyLegacy(v) {
			merged["status"] = v
		}
	}
	sources := make([]any, 0, len(img.Files))
	for _, f := range img.Files {
		sources = append(sources, map[string]any{"path": f.Rel, "source": string(f.Kind)})
	}
	merged["legacy_sources"] = sources
	return merged, conflicts
}

var legacyProjectStatusOverride = map[string]string{
	"node1-cpu-temp-monitor-20260630-133526": "completed",
	"report-revision-20260615-142136":        "completed",
	"weekly-analysis-20260616-073701":        "completed",
	"tech-proposal-revision-20260615-180841": "active",
}

// mergeLegacyTask merges the task copies: team primary, global fills the
// executor-side fields that the team writer omits.
func mergeLegacyTask(t *corpusTask) map[string]any {
	var team, global map[string]any
	for _, f := range t.Sources {
		if f.Kind == CorpTaskTeam && team == nil {
			team = f.Meta
		}
		if f.Kind == CorpTaskGlobal && global == nil {
			global = f.Meta
		}
	}
	merged := map[string]any{}
	if global != nil {
		for k, v := range global {
			merged[k] = v
		}
	}
	if team != nil {
		for k, v := range team {
			merged[k] = v
		}
	}
	merged["task_id"] = t.TaskID
	if t.ProjectID != "" {
		merged["project_id"] = t.ProjectID
	}
	for _, key := range []string{"executor", "executor_type", "project_room_id"} {
		if global != nil {
			if v, ok := global[key]; ok && !isEmptyLegacy(v) {
				merged[key] = v
				continue
			}
		}
		if team != nil {
			if v, ok := team[key]; ok && !isEmptyLegacy(v) {
				merged[key] = v
			}
		}
	}
	if v := earliestLegacyTime(global, team, "created_at"); v != "" {
		merged["created_at"] = v
	}
	if v := earliestLegacyTime(global, team, "assigned_at"); v != "" {
		merged["assigned_at"] = v
	}
	if v := earliestLegacyTime(global, team, "acknowledged_at"); v != "" {
		merged["acknowledged_at"] = v
	}
	if v := latestLegacyTime(global, team, "submitted_at"); v != "" {
		merged["submitted_at"] = v
	}
	if v := latestLegacyTime(global, team, "updated_at"); v != "" {
		merged["updated_at"] = v
	}
	if v := latestLegacyTime(global, team, "completed_at"); v != "" {
		merged["completed_at"] = v
	}
	sources := make([]any, 0, len(t.Sources))
	for _, f := range t.Sources {
		sources = append(sources, map[string]any{"path": f.Rel, "source": string(f.Kind)})
	}
	merged["legacy_sources"] = sources
	return merged
}

// attachMergedTasks merges the tasks listed inside the project image with the
// task-directory copies of the same ids, then writes the union back in stable
// order (project-listed order, then directory-only tasks).
func attachMergedTasks(img *LegacyProjectImage, tasks map[string]*corpusTask) {
	byID := map[string]map[string]any{}
	var order []string
	appendTask := func(m map[string]any) {
		tid := legacyMetaString(m, "task_id")
		if tid == "" {
			tid = legacyMetaString(m, "taskId")
		}
		if tid == "" {
			return
		}
		prev, seen := byID[tid]
		if !seen {
			byID[tid] = m
			order = append(order, tid)
			return
		}
		for k, v := range m {
			if _, ok := prev[k]; !ok {
				prev[k] = v
			}
		}
	}
	for _, f := range img.Files {
		for _, m := range legacyTasks(f.Meta) {
			appendTask(m)
		}
	}
	for _, t := range tasks {
		if t.ProjectID == img.ProjectID {
			appendTask(t.Merged)
		}
	}
	mergedTasks := make([]any, 0, len(order))
	for _, tid := range order {
		mergedTasks = append(mergedTasks, byID[tid])
	}
	img.Merged["tasks"] = mergedTasks
}

func isEmptyLegacy(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(x) == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

func earliestLegacyTime(a, b map[string]any, key string) string {
	va, vb := legacyMetaString(a, key), legacyMetaString(b, key)
	switch {
	case va == "":
		return vb
	case vb == "":
		return va
	case va <= vb:
		return va
	default:
		return vb
	}
}

func latestLegacyTime(a, b map[string]any, key string) string {
	va, vb := legacyMetaString(a, key), legacyMetaString(b, key)
	switch {
	case va == "":
		return vb
	case vb == "":
		return va
	case va >= vb:
		return va
	default:
		return vb
	}
}
