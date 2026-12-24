package resources

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MigrationExport is the on-disk output of agentteams-export.
type MigrationExport struct {
	Dir                   string
	ExportedAt            string
	Namespace             string
	Counts                map[string]int
	Workers               []json.RawMessage
	Teams                 []json.RawMessage
	Humans                []json.RawMessage
	Managers              []json.RawMessage
	Loops                 []json.RawMessage
	ModelAccessTables     []json.RawMessage
	ExternalAgents        []json.RawMessage
	ExternalAgentsPresent bool
}

// VerifyOptions controls whether unmigrated inventory is reported as a
// difference instead of a warning.
type VerifyOptions struct {
	Strict bool
}

// VerifyCount reports the export, database, and manifest count for a resource.
type VerifyCount struct {
	Export   int `json:"export"`
	DB       int `json:"db"`
	Manifest int `json:"manifest"`
}

// VerifyDifference is one blocking discrepancy between the export and the
// service database. Detail contains field paths or names, never field values.
type VerifyDifference struct {
	Resource string `json:"resource"`
	Kind     string `json:"kind"`
	Name     string `json:"name,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// VerifyWarning is a non-blocking observation such as an unmigrated
// compatibility object or a UID that cannot be verified from the schema.
type VerifyWarning struct {
	Resource string `json:"resource"`
	Kind     string `json:"kind"`
	Name     string `json:"name,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// VerifyLoop is one Loop CR reported as compatibility-only inventory.
type VerifyLoop struct {
	Name     string `json:"name"`
	TaskID   string `json:"taskID,omitempty"`
	TeamName string `json:"teamName,omitempty"`
	LoopType string `json:"loopType,omitempty"`
	Schedule string `json:"schedule,omitempty"`
	State    string `json:"state,omitempty"`
}

// VerifyLoops reports the Loop CR inventory. Loop CRs are not migrated into
// work.loops and are never silently treated as absent.
type VerifyLoops struct {
	Status        string       `json:"status"`
	Count         int          `json:"count"`
	ManifestCount int          `json:"manifestCount"`
	Items         []VerifyLoop `json:"items"`
}

// VerifyExternalAgent is one ExternalAgent CR found in an optional export
// file. The current agentteams-export does not create this file.
type VerifyExternalAgent struct {
	Name       string `json:"name"`
	OwnerHuman string `json:"ownerHuman,omitempty"`
	Role       string `json:"role,omitempty"`
	Type       string `json:"type,omitempty"`
	Status     string `json:"status,omitempty"`
}

// VerifyExternalAgents reports whether ExternalAgent inventory was available.
// ExternalAgent has no service database table and is not part of the six
// business resource types handled by the current export endpoint.
type VerifyExternalAgents struct {
	Status string                `json:"status"`
	Count  int                   `json:"count"`
	Items  []VerifyExternalAgent `json:"items"`
}

// VerifySummary is the count summary of a verification report.
type VerifySummary struct {
	Differences   int `json:"differences"`
	Warnings      int `json:"warnings"`
	ExportItems   int `json:"exportItems"`
	DBActiveItems int `json:"dbActiveItems"`
}

// VerifyReport is the stable JSON report printed by agentteams-verify.
type VerifyReport struct {
	OK             bool                   `json:"ok"`
	Strict         bool                   `json:"strict"`
	ExportDir      string                 `json:"exportDir"`
	ExportedAt     string                 `json:"exportedAt,omitempty"`
	Namespace      string                 `json:"namespace,omitempty"`
	Counts         map[string]VerifyCount `json:"counts"`
	Loops          VerifyLoops            `json:"loops"`
	ExternalAgents VerifyExternalAgents   `json:"externalAgents"`
	Differences    []VerifyDifference     `json:"differences"`
	Warnings       []VerifyWarning        `json:"warnings"`
	Summary        VerifySummary          `json:"summary"`
}

// LoadMigrationExport reads an agentteams-export directory. manifest.json is
// required; per-resource files may be absent when the manifest also reports
// zero items for that resource.
func LoadMigrationExport(dir string) (*MigrationExport, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("export directory is required")
	}
	manifestRaw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("read manifest.json: %w", err)
	}
	var manifest struct {
		ExportedAt string         `json:"exportedAt"`
		Namespace  string         `json:"namespace"`
		Counts     map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return nil, fmt.Errorf("decode manifest.json: %w", err)
	}
	exp := &MigrationExport{
		Dir:        dir,
		ExportedAt: manifest.ExportedAt,
		Namespace:  manifest.Namespace,
		Counts:     manifest.Counts,
	}
	if exp.Counts == nil {
		exp.Counts = map[string]int{}
	}
	load := func(file, manifestKey string) ([]json.RawMessage, error) {
		return loadVerifyItems(dir, file, manifestKey, exp.Counts)
	}
	if exp.Workers, err = load("workers.json", "workers"); err != nil {
		return nil, err
	}
	if exp.Teams, err = load("teams.json", "teams"); err != nil {
		return nil, err
	}
	if exp.Humans, err = load("humans.json", "humans"); err != nil {
		return nil, err
	}
	if exp.Managers, err = load("managers.json", "managers"); err != nil {
		return nil, err
	}
	if exp.Loops, err = load("loops.json", "loops"); err != nil {
		return nil, err
	}
	if exp.ModelAccessTables, err = load("model-access-tables.json", "modelAccessTables"); err != nil {
		return nil, err
	}
	exp.ExternalAgents, exp.ExternalAgentsPresent, err = loadOptionalVerifyItems(dir, "externalagents.json")
	if err != nil {
		return nil, err
	}
	return exp, nil
}

func loadVerifyItems(dir, file, manifestKey string, counts map[string]int) ([]json.RawMessage, error) {
	raw, err := os.ReadFile(filepath.Join(dir, file))
	if errors.Is(err, os.ErrNotExist) {
		if n, ok := counts[manifestKey]; ok && n > 0 {
			return nil, fmt.Errorf("export is missing %s but manifest reports %s=%d", file, manifestKey, n)
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	items, err := decodeVerifyItems(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return items, nil
}

func loadOptionalVerifyItems(dir, file string) ([]json.RawMessage, bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, file))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", file, err)
	}
	items, err := decodeVerifyItems(raw)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", file, err)
	}
	return items, true, nil
}

// decodeVerifyItems accepts the three shapes emitted by kubectl and
// agentteams-export: a List object, a bare array, or one object.
func decodeVerifyItems(raw []byte) ([]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("file is empty")
	}
	switch trimmed[0] {
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("decode array: %w", err)
		}
		return items, nil
	case '{':
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			return nil, fmt.Errorf("decode object: %w", err)
		}
		if itemsRaw, ok := probe["items"]; ok {
			var items []json.RawMessage
			if err := json.Unmarshal(itemsRaw, &items); err != nil {
				return nil, fmt.Errorf("decode items: %w", err)
			}
			return items, nil
		}
		return []json.RawMessage{json.RawMessage(trimmed)}, nil
	default:
		if string(trimmed) == "null" {
			return nil, nil
		}
		return nil, errors.New("file is not a JSON object or array")
	}
}

type verifySnapshot struct {
	workers     map[string]*Worker
	teams       map[string]*TeamRecord
	humans      map[string]*HumanRecord
	managers    map[string]*ManagerRecord
	tables      map[string]*ModelAccessTableRecord
	memberships map[string]*WorkerMembership
	humanAccess map[string]*HumanAccess
}

// VerifyMigration compares the export with the service resource tables and
// their relation tables. It is read-only.
func (s *SQLStore) VerifyMigration(ctx context.Context, exp *MigrationExport, opts VerifyOptions) (*VerifyReport, error) {
	if exp == nil {
		return nil, errors.New("nil migration export")
	}
	snap, err := loadVerifySnapshot(ctx, s)
	if err != nil {
		return nil, err
	}
	return buildVerifyReport(exp, snap, opts)
}

func loadVerifySnapshot(ctx context.Context, s *SQLStore) (*verifySnapshot, error) {
	workers, err := s.List(ctx, ListFilter{})
	if err != nil {
		return nil, fmt.Errorf("list workers: %w", err)
	}
	teams, err := s.ListTeams(ctx)
	if err != nil {
		return nil, fmt.Errorf("list teams: %w", err)
	}
	humans, err := s.ListHumans(ctx)
	if err != nil {
		return nil, fmt.Errorf("list humans: %w", err)
	}
	managers, err := s.ListManagers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list managers: %w", err)
	}
	tables, err := s.ListModelAccessTables(ctx)
	if err != nil {
		return nil, fmt.Errorf("list model access tables: %w", err)
	}
	memberships, err := s.ListWorkerMemberships(ctx)
	if err != nil {
		return nil, fmt.Errorf("list worker memberships: %w", err)
	}
	humanAccess, err := s.ListHumanAccess(ctx)
	if err != nil {
		return nil, fmt.Errorf("list human access: %w", err)
	}
	snap := &verifySnapshot{
		workers:     make(map[string]*Worker, len(workers)),
		teams:       make(map[string]*TeamRecord, len(teams)),
		humans:      make(map[string]*HumanRecord, len(humans)),
		managers:    make(map[string]*ManagerRecord, len(managers)),
		tables:      make(map[string]*ModelAccessTableRecord, len(tables)),
		memberships: memberships,
		humanAccess: humanAccess,
	}
	for _, w := range workers {
		snap.workers[w.Name] = w
	}
	for _, t := range teams {
		snap.teams[t.Slug] = t
	}
	for _, h := range humans {
		snap.humans[h.Username] = h
	}
	for _, m := range managers {
		snap.managers[m.Name] = m
	}
	for _, t := range tables {
		snap.tables[t.Name] = t
	}
	return snap, nil
}

type verifyLoopDocument struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		TaskID   string `json:"taskID"`
		TeamName string `json:"teamName"`
		LoopType string `json:"loopType"`
		Schedule string `json:"schedule"`
	} `json:"spec"`
	Status struct {
		State string `json:"state"`
	} `json:"status"`
}

type verifyExternalAgentDocument struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		OwnerHuman string `json:"ownerHuman"`
		Role       string `json:"role"`
		Type       string `json:"type"`
	} `json:"spec"`
	Status struct {
		Status string `json:"status"`
	} `json:"status"`
}

func buildVerifyReport(exp *MigrationExport, snap *verifySnapshot, opts VerifyOptions) (*VerifyReport, error) {
	report := &VerifyReport{
		Strict:         opts.Strict,
		ExportDir:      exp.Dir,
		ExportedAt:     exp.ExportedAt,
		Namespace:      exp.Namespace,
		Counts:         map[string]VerifyCount{},
		Loops:          VerifyLoops{Status: "none", Items: []VerifyLoop{}},
		ExternalAgents: VerifyExternalAgents{Status: "not_covered", Items: []VerifyExternalAgent{}},
		Differences:    []VerifyDifference{},
		Warnings:       []VerifyWarning{},
	}
	addDiff := func(resource, kind, name, detail string) {
		report.Differences = append(report.Differences, VerifyDifference{
			Resource: resource, Kind: kind, Name: name, Detail: detail,
		})
	}
	addWarning := func(resource, kind, name, detail string) {
		report.Warnings = append(report.Warnings, VerifyWarning{
			Resource: resource, Kind: kind, Name: name, Detail: detail,
		})
	}

	workerRaws, err := indexVerifyItems("workers", exp.Workers)
	if err != nil {
		return nil, err
	}
	teamRaws, err := indexVerifyItems("teams", exp.Teams)
	if err != nil {
		return nil, err
	}
	humanRaws, err := indexVerifyItems("humans", exp.Humans)
	if err != nil {
		return nil, err
	}
	managerRaws, err := indexVerifyItems("managers", exp.Managers)
	if err != nil {
		return nil, err
	}
	tableRaws, err := indexVerifyItems("modelAccessTables", exp.ModelAccessTables)
	if err != nil {
		return nil, err
	}
	loopRaws, err := indexVerifyItems("loops", exp.Loops)
	if err != nil {
		return nil, err
	}
	externalRaws, err := indexVerifyItems("externalAgents", exp.ExternalAgents)
	if err != nil {
		return nil, err
	}

	workerDocs := make(map[string]workerDocument, len(workerRaws))
	for _, name := range sortedMapKeys(workerRaws) {
		var doc workerDocument
		if err := json.Unmarshal(workerRaws[name], &doc); err != nil {
			return nil, fmt.Errorf("workers %q: %w", name, err)
		}
		workerDocs[name] = doc
	}
	teamDocs := make(map[string]TeamDocument, len(teamRaws))
	for _, name := range sortedMapKeys(teamRaws) {
		var doc TeamDocument
		if err := json.Unmarshal(teamRaws[name], &doc); err != nil {
			return nil, fmt.Errorf("teams %q: %w", name, err)
		}
		teamDocs[name] = doc
	}
	humanDocs := make(map[string]HumanDocument, len(humanRaws))
	for _, name := range sortedMapKeys(humanRaws) {
		var doc HumanDocument
		if err := json.Unmarshal(humanRaws[name], &doc); err != nil {
			return nil, fmt.Errorf("humans %q: %w", name, err)
		}
		humanDocs[name] = doc
	}
	tableDocs := make(map[string]modelAccessTableDocument, len(tableRaws))
	for _, name := range sortedMapKeys(tableRaws) {
		var doc modelAccessTableDocument
		if err := json.Unmarshal(tableRaws[name], &doc); err != nil {
			return nil, fmt.Errorf("modelAccessTables %q: %w", name, err)
		}
		tableDocs[name] = doc
	}

	if len(workerRaws) > 0 {
		addWarning("workers", "uid_verification_unavailable", "",
			"res.workers has no worker_uid column; worker UID equality is not verified")
		addWarning("workers", "fields_not_fully_verified", "",
			"Worker CR fields outside the res.workers schema are not stored and were not compared")
	}
	if len(managerRaws) > 0 {
		addWarning("managers", "uid_verification_unavailable", "",
			"managers.manager_uid has no CR annotation convention; manager UID equality is not verified")
	}

	checkManifest := func(key string, actual int) {
		if n, ok := exp.Counts[key]; ok && n != actual {
			addDiff("manifest", "count_mismatch", key, fmt.Sprintf("manifest=%d files=%d", n, actual))
		}
	}
	checkManifest("workers", len(workerRaws))
	checkManifest("teams", len(teamRaws))
	checkManifest("humans", len(humanRaws))
	checkManifest("managers", len(managerRaws))
	checkManifest("loops", len(loopRaws))
	checkManifest("modelAccessTables", len(tableRaws))

	setCount := func(key string, exportCount, dbCount int) {
		report.Counts[key] = VerifyCount{
			Export:   exportCount,
			DB:       dbCount,
			Manifest: exp.Counts[key],
		}
	}
	setCount("workers", len(workerRaws), len(snap.workers))
	setCount("teams", len(teamRaws), len(snap.teams))
	setCount("humans", len(humanRaws), len(snap.humans))
	setCount("managers", len(managerRaws), len(snap.managers))
	setCount("modelAccessTables", len(tableRaws), len(snap.tables))
	report.Loops.Count = len(loopRaws)
	report.Loops.ManifestCount = exp.Counts["loops"]

	compareNames := func(resource string, exportItems map[string]json.RawMessage, dbNames map[string]bool) {
		for _, name := range sortedMapKeys(exportItems) {
			if !dbNames[name] {
				addDiff(resource, "missing_in_db", name, "")
			}
		}
		for _, name := range sortedMapKeys(dbNames) {
			if _, ok := exportItems[name]; !ok {
				addDiff(resource, "unexpected_in_db", name, "")
			}
		}
	}
	compareNames("workers", workerRaws, boolOf(snap.workers))
	compareNames("teams", teamRaws, boolOf(snap.teams))
	compareNames("humans", humanRaws, boolOf(snap.humans))
	compareNames("managers", managerRaws, boolOf(snap.managers))
	compareNames("modelAccessTables", tableRaws, boolOf(snap.tables))

	for _, name := range sortedMapKeys(teamRaws) {
		rec, ok := snap.teams[name]
		if !ok {
			continue
		}
		if len(rec.Document) == 0 {
			addDiff("teams", "document_missing", name, "res.team_projections has no stored document")
		} else {
			paths, err := diffStoredDocument(teamRaws[name], rec.Document)
			if err != nil {
				return nil, fmt.Errorf("teams %q stored document: %w", name, err)
			}
			if len(paths) > 0 {
				addDiff("teams", "field_mismatch", name, formatFieldPaths(paths))
			}
		}
		var columnDiffs []string
		doc := teamDocs[name]
		if rec.DisplayName != doc.Spec.TeamName {
			columnDiffs = append(columnDiffs, "teams.display_name")
		}
		if rec.Status != phaseOr(doc.Status.Phase) {
			columnDiffs = append(columnDiffs, "teams.status")
		}
		if len(columnDiffs) > 0 {
			addDiff("teams", "field_mismatch", name, strings.Join(columnDiffs, ", "))
		}
		addUIDChecks("teams", name, doc.Metadata.Annotations[TeamIDAnnotation], rec.TeamUID, addDiff, addWarning)
	}

	for _, name := range sortedMapKeys(humanRaws) {
		rec, ok := snap.humans[name]
		if !ok {
			continue
		}
		if len(rec.Document) == 0 {
			addDiff("humans", "document_missing", name, "res.humans has no stored document")
		} else {
			paths, err := diffStoredDocument(humanRaws[name], rec.Document)
			if err != nil {
				return nil, fmt.Errorf("humans %q stored document: %w", name, err)
			}
			if len(paths) > 0 {
				addDiff("humans", "field_mismatch", name, formatFieldPaths(paths))
			}
		}
		addUIDChecks("humans", name, humanDocs[name].Metadata.Annotations[HumanIDAnnotation], rec.HumanUID, addDiff, addWarning)
	}

	for _, name := range sortedMapKeys(managerRaws) {
		rec, ok := snap.managers[name]
		if !ok {
			continue
		}
		if len(rec.Document) == 0 {
			addDiff("managers", "document_missing", name, "res.managers has no stored document")
		} else {
			paths, err := diffStoredDocument(managerRaws[name], rec.Document)
			if err != nil {
				return nil, fmt.Errorf("managers %q stored document: %w", name, err)
			}
			if len(paths) > 0 {
				addDiff("managers", "field_mismatch", name, formatFieldPaths(paths))
			}
		}
	}

	for _, name := range sortedMapKeys(tableRaws) {
		rec, ok := snap.tables[name]
		if !ok {
			continue
		}
		if len(rec.Document) == 0 {
			addDiff("modelAccessTables", "document_missing", name, "res.model_access_tables has no stored document")
		} else {
			paths, err := diffStoredDocument(tableRaws[name], rec.Document)
			if err != nil {
				return nil, fmt.Errorf("modelAccessTables %q stored document: %w", name, err)
			}
			if len(paths) > 0 {
				addDiff("modelAccessTables", "field_mismatch", name, formatFieldPaths(paths))
			}
		}
		addUIDChecks("modelAccessTables", name, tableDocs[name].Metadata.Annotations[ModelAccessTableIDAnnotation], rec.TableUID, addDiff, addWarning)
	}

	for _, name := range sortedMapKeys(workerRaws) {
		rec, ok := snap.workers[name]
		if !ok {
			continue
		}
		doc := workerDocs[name]
		expected, err := workerFromDocument(name, &doc, time.Unix(0, 0).UTC())
		if err != nil {
			return nil, fmt.Errorf("workers %q: %w", name, err)
		}
		paths, err := compareWorkerForVerify(expected, rec)
		if err != nil {
			return nil, fmt.Errorf("workers %q: %w", name, err)
		}
		if len(paths) > 0 {
			addDiff("workers", "field_mismatch", name, formatFieldPaths(paths))
		}
	}

	verifiedTeamUIDs := make(map[string]bool, len(snap.teams))
	for _, rec := range snap.teams {
		verifiedTeamUIDs[rec.TeamUID] = true
	}
	for _, name := range sortedMapKeys(teamRaws) {
		rec, ok := snap.teams[name]
		if !ok {
			continue
		}
		expected := make(map[string]string)
		for _, ref := range teamDocs[name].Spec.WorkerMembers {
			worker := strings.TrimSpace(ref.Name)
			if worker == "" {
				continue
			}
			expected[worker] = strings.TrimSpace(ref.Role)
		}
		actual := make(map[string]*WorkerMembership)
		for _, m := range snap.memberships {
			if m.TeamUID == rec.TeamUID {
				actual[m.WorkerName] = m
			}
		}
		for _, worker := range sortedMapKeys(expected) {
			role := expected[worker]
			m, present := snap.memberships[worker]
			if !present {
				addDiff("workerMemberships", "relation_missing_in_db", name+"/"+worker, "role="+role)
				continue
			}
			if m.TeamUID != rec.TeamUID {
				addDiff("workerMemberships", "worker_team_mismatch", name+"/"+worker,
					fmt.Sprintf("expected team_uid=%s actual team_uid=%s", rec.TeamUID, m.TeamUID))
				continue
			}
			if m.Role != role {
				addDiff("workerMemberships", "relation_role_mismatch", name+"/"+worker,
					fmt.Sprintf("expected role=%s actual role=%s", role, m.Role))
			}
			if m.TeamSlug != name {
				addDiff("workerMemberships", "relation_team_slug_mismatch", name+"/"+worker,
					fmt.Sprintf("expected team_slug=%s actual team_slug=%s", name, m.TeamSlug))
			}
		}
		for _, worker := range sortedMapKeys(actual) {
			if _, ok := expected[worker]; !ok {
				addDiff("workerMemberships", "relation_unexpected_in_db", name+"/"+worker, "role="+actual[worker].Role)
			}
		}
	}
	for _, worker := range sortedMapKeys(snap.memberships) {
		m := snap.memberships[worker]
		var reasons []string
		if !verifiedTeamUIDs[m.TeamUID] {
			reasons = append(reasons, "team_uid="+m.TeamUID+" not found in res.teams")
		}
		if _, ok := snap.workers[worker]; !ok {
			reasons = append(reasons, "worker not found in res.workers")
		}
		if len(reasons) > 0 {
			addDiff("workerMemberships", "relation_orphan", worker, strings.Join(reasons, "; "))
		}
	}

	for _, name := range sortedMapKeys(humanRaws) {
		rec, ok := snap.humans[name]
		if !ok {
			continue
		}
		doc := humanDocs[name]
		expectedTeams := verifySet(doc.Spec.AccessibleTeams)
		expectedWorkers := verifySet(doc.Spec.AccessibleWorkers)
		acc := snap.humanAccess[rec.HumanUID]
		if acc == nil {
			acc = &HumanAccess{}
		}
		actualTeams := verifySet(acc.Teams)
		actualWorkers := verifySet(acc.Workers)
		for _, team := range sortedMapKeys(expectedTeams) {
			if !actualTeams[team] {
				addDiff("humanTeams", "relation_missing_in_db", name+"/"+team, "")
			}
		}
		for _, team := range sortedMapKeys(actualTeams) {
			if !expectedTeams[team] {
				addDiff("humanTeams", "relation_unexpected_in_db", name+"/"+team, "")
			}
			if _, ok := snap.teams[team]; !ok {
				addWarning("humanTeams", "unresolved_team", name+"/"+team, "team_slug not found in res.teams")
			}
		}
		for _, worker := range sortedMapKeys(expectedWorkers) {
			if !actualWorkers[worker] {
				addDiff("humanWorkers", "relation_missing_in_db", name+"/"+worker, "")
			}
		}
		for _, worker := range sortedMapKeys(actualWorkers) {
			if !expectedWorkers[worker] {
				addDiff("humanWorkers", "relation_unexpected_in_db", name+"/"+worker, "")
			}
			if _, ok := snap.workers[worker]; !ok {
				addWarning("humanWorkers", "unresolved_worker", name+"/"+worker, "worker not found in res.workers")
			}
		}
	}

	for _, name := range sortedMapKeys(loopRaws) {
		var doc verifyLoopDocument
		if err := json.Unmarshal(loopRaws[name], &doc); err != nil {
			return nil, fmt.Errorf("loops %q: %w", name, err)
		}
		report.Loops.Items = append(report.Loops.Items, VerifyLoop{
			Name:     name,
			TaskID:   doc.Spec.TaskID,
			TeamName: doc.Spec.TeamName,
			LoopType: doc.Spec.LoopType,
			Schedule: doc.Spec.Schedule,
			State:    doc.Status.State,
		})
	}
	if len(report.Loops.Items) > 0 {
		report.Loops.Status = "unmigrated"
		if opts.Strict {
			for _, item := range report.Loops.Items {
				addDiff("loops", "unmigrated", item.Name,
					"Loop CR is compatibility-only and is not migrated into work.loops")
			}
		} else {
			addWarning("loops", "unmigrated", "",
				fmt.Sprintf("%d Loop CR(s) are compatibility-only and are not migrated into work.loops", len(report.Loops.Items)))
		}
	}
	sort.Slice(report.Loops.Items, func(i, j int) bool {
		return report.Loops.Items[i].Name < report.Loops.Items[j].Name
	})

	for _, name := range sortedMapKeys(externalRaws) {
		var doc verifyExternalAgentDocument
		if err := json.Unmarshal(externalRaws[name], &doc); err != nil {
			return nil, fmt.Errorf("externalAgents %q: %w", name, err)
		}
		report.ExternalAgents.Items = append(report.ExternalAgents.Items, VerifyExternalAgent{
			Name:       name,
			OwnerHuman: doc.Spec.OwnerHuman,
			Role:       doc.Spec.Role,
			Type:       doc.Spec.Type,
			Status:     doc.Status.Status,
		})
	}
	sort.Slice(report.ExternalAgents.Items, func(i, j int) bool {
		return report.ExternalAgents.Items[i].Name < report.ExternalAgents.Items[j].Name
	})
	if exp.ExternalAgentsPresent {
		report.ExternalAgents.Count = len(report.ExternalAgents.Items)
		if len(report.ExternalAgents.Items) > 0 {
			report.ExternalAgents.Status = "unmigrated"
			if opts.Strict {
				for _, item := range report.ExternalAgents.Items {
					addDiff("externalAgents", "unmigrated", item.Name,
						"ExternalAgent CR is not migrated into service storage")
				}
			} else {
				addWarning("externalAgents", "unmigrated", "",
					fmt.Sprintf("%d ExternalAgent CR(s) are not migrated into service storage", len(report.ExternalAgents.Items)))
			}
		} else {
			report.ExternalAgents.Status = "none"
		}
	} else {
		detail := "agentteams-export does not include ExternalAgent inventory; ExternalAgent migration coverage cannot be verified"
		if opts.Strict {
			addDiff("externalAgents", "not_covered", "", detail)
		} else {
			addWarning("externalAgents", "not_covered", "", detail)
		}
	}

	sort.Slice(report.Differences, func(i, j int) bool {
		a, b := report.Differences[i], report.Differences[j]
		if a.Resource != b.Resource {
			return a.Resource < b.Resource
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Detail < b.Detail
	})
	sort.Slice(report.Warnings, func(i, j int) bool {
		a, b := report.Warnings[i], report.Warnings[j]
		if a.Resource != b.Resource {
			return a.Resource < b.Resource
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Detail < b.Detail
	})
	report.OK = len(report.Differences) == 0
	report.Summary = VerifySummary{
		Differences:   len(report.Differences),
		Warnings:      len(report.Warnings),
		ExportItems:   len(workerRaws) + len(teamRaws) + len(humanRaws) + len(managerRaws) + len(tableRaws) + len(loopRaws) + len(externalRaws),
		DBActiveItems: len(snap.workers) + len(snap.teams) + len(snap.humans) + len(snap.managers) + len(snap.tables),
	}
	return report, nil
}

// Digest returns a stable hash of the report contents used as the audit
// request id. Path and export timestamp are intentionally excluded so a
// repeated run over the same findings deduplicates.
func (r *VerifyReport) Digest() (string, error) {
	payload := struct {
		Namespace      string                 `json:"namespace"`
		Strict         bool                   `json:"strict"`
		Counts         map[string]VerifyCount `json:"counts"`
		Loops          VerifyLoops            `json:"loops"`
		ExternalAgents VerifyExternalAgents   `json:"externalAgents"`
		Differences    []VerifyDifference     `json:"differences"`
		Warnings       []VerifyWarning        `json:"warnings"`
		Summary        VerifySummary          `json:"summary"`
	}{
		Namespace:      r.Namespace,
		Strict:         r.Strict,
		Counts:         r.Counts,
		Loops:          r.Loops,
		ExternalAgents: r.ExternalAgents,
		Differences:    r.Differences,
		Warnings:       r.Warnings,
		Summary:        r.Summary,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func indexVerifyItems(resource string, items []json.RawMessage) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(items))
	for i, raw := range items {
		var probe struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			return nil, fmt.Errorf("%s item %d: %w", resource, i, err)
		}
		name := strings.TrimSpace(probe.Metadata.Name)
		if name == "" {
			return nil, fmt.Errorf("%s item %d: metadata.name is required", resource, i)
		}
		if _, exists := out[name]; exists {
			return nil, fmt.Errorf("%s: duplicate metadata.name %q", resource, name)
		}
		out[name] = raw
	}
	return out, nil
}

func addUIDChecks(resource, name, annotation, dbUID string, addDiff func(string, string, string, string), addWarning func(string, string, string, string)) {
	annotation = strings.TrimSpace(annotation)
	if annotation == "" {
		addWarning(resource, "uid_annotation_missing", name, "CR has no UID annotation; res row UID is authoritative")
		return
	}
	if !ValidTeamUID(annotation) {
		addDiff(resource, "uid_annotation_invalid", name, fmt.Sprintf("annotation=%q is not a 26-char ULID", annotation))
		return
	}
	if dbUID == "" {
		addDiff(resource, "uid_missing_in_db", name, "res row has no UID")
		return
	}
	if annotation != dbUID {
		addDiff(resource, "uid_mismatch", name, fmt.Sprintf("annotation=%s db=%s", annotation, dbUID))
	}
}

func compareWorkerForVerify(expected, actual *Worker) ([]string, error) {
	expectedSpec := expected.Spec()
	actualSpec := actual.Spec()
	expectedSpec.TeamSlug = ""
	actualSpec.TeamSlug = ""
	paths := make(map[string]struct{})
	expectedSpecMap, err := structJSONObject(expectedSpec)
	if err != nil {
		return nil, err
	}
	actualSpecMap, err := structJSONObject(actualSpec)
	if err != nil {
		return nil, err
	}
	diffJSONPaths("spec", expectedSpecMap, actualSpecMap, paths)

	expectedStatus := workerObservedVerifyView{
		Phase:            expected.ObservedPhase,
		ContainerState:   expected.ObservedContainerState,
		MatrixUserID:     expected.MatrixUserID,
		RoomID:           expected.RoomID,
		Message:          expected.Message,
		AgentStatus:      expected.AgentStatus,
		RunningTaskCount: expected.RunningTaskCount,
		LastActiveAt:     verifyTimeKey(expected.LastActiveAt),
		LastRunAt:        verifyTimeKey(expected.LastRunAt),
		LastFinishAt:     verifyTimeKey(expected.LastFinishAt),
	}
	actualStatus := workerObservedVerifyView{
		Phase:            actual.ObservedPhase,
		ContainerState:   actual.ObservedContainerState,
		MatrixUserID:     actual.MatrixUserID,
		RoomID:           actual.RoomID,
		Message:          actual.Message,
		AgentStatus:      actual.AgentStatus,
		RunningTaskCount: actual.RunningTaskCount,
		LastActiveAt:     verifyTimeKey(actual.LastActiveAt),
		LastRunAt:        verifyTimeKey(actual.LastRunAt),
		LastFinishAt:     verifyTimeKey(actual.LastFinishAt),
	}
	expectedStatusMap, err := structJSONObject(expectedStatus)
	if err != nil {
		return nil, err
	}
	actualStatusMap, err := structJSONObject(actualStatus)
	if err != nil {
		return nil, err
	}
	diffJSONPaths("status", expectedStatusMap, actualStatusMap, paths)
	return sortedPaths(paths), nil
}

type workerObservedVerifyView struct {
	Phase            string `json:"phase"`
	ContainerState   string `json:"containerState"`
	MatrixUserID     string `json:"matrixUserID"`
	RoomID           string `json:"roomID"`
	Message          string `json:"message"`
	AgentStatus      string `json:"agentStatus"`
	RunningTaskCount *int   `json:"runningTaskCount"`
	LastActiveAt     string `json:"lastActiveAt"`
	LastRunAt        string `json:"lastRunAt"`
	LastFinishAt     string `json:"lastFinishAt"`
}

func verifyTimeKey(t *time.Time) string {
	if t == nil {
		return ""
	}
	return strconv.FormatInt(t.UTC().UnixMicro(), 10)
}

func structJSONObject(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func diffStoredDocument(exportRaw, dbRaw []byte) ([]string, error) {
	exportObj, err := decodeStoredDocument(exportRaw)
	if err != nil {
		return nil, err
	}
	dbObj, err := decodeStoredDocument(dbRaw)
	if err != nil {
		return nil, err
	}
	paths := make(map[string]struct{})
	diffJSONPaths("", exportObj, dbObj, paths)
	return sortedPaths(paths), nil
}

func decodeStoredDocument(raw []byte) (map[string]any, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	if meta, ok := obj["metadata"].(map[string]any); ok {
		// These Kubernetes metadata fields change on every controller
		// write/status update and are not part of the stored business
		// projection.
		for _, key := range []string{"resourceVersion", "managedFields", "creationTimestamp", "generation"} {
			delete(meta, key)
		}
	}
	return obj, nil
}

func diffJSONPaths(path string, a, b any, out map[string]struct{}) {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			addDiffPath(out, path)
			return
		}
		keys := make(map[string]struct{}, len(av)+len(bv))
		for k := range av {
			keys[k] = struct{}{}
		}
		for k := range bv {
			keys[k] = struct{}{}
		}
		for _, key := range sortedMapKeys(keys) {
			child := key
			if path != "" {
				child = path + "." + key
			}
			avv, aok := av[key]
			bvv, bok := bv[key]
			if !aok || !bok {
				addDiffPath(out, child)
				continue
			}
			diffJSONPaths(child, avv, bvv, out)
		}
	case []any:
		bv, ok := b.([]any)
		if !ok {
			addDiffPath(out, path)
			return
		}
		if len(av) != len(bv) {
			addDiffPath(out, path)
			return
		}
		for i := range av {
			child := fmt.Sprintf("%s[%d]", path, i)
			if path == "" {
				child = fmt.Sprintf("[%d]", i)
			}
			diffJSONPaths(child, av[i], bv[i], out)
		}
	default:
		if !reflect.DeepEqual(a, b) {
			addDiffPath(out, path)
		}
	}
}

func addDiffPath(out map[string]struct{}, path string) {
	if path == "" {
		path = "document"
	}
	out[path] = struct{}{}
}

func sortedPaths(paths map[string]struct{}) []string {
	out := make([]string, 0, len(paths))
	for path := range paths {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func formatFieldPaths(paths []string) string {
	const limit = 20
	if len(paths) > limit {
		return strings.Join(paths[:limit], ", ") + fmt.Sprintf(" (+%d more)", len(paths)-limit)
	}
	return strings.Join(paths, ", ")
}

func verifySet(values []string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		out[value] = true
	}
	return out
}

func sortedMapKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func boolOf[T any](m map[string]T) map[string]bool {
	out := make(map[string]bool, len(m))
	for key := range m {
		out[key] = true
	}
	return out
}
