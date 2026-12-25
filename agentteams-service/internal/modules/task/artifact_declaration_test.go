package task

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const testArtifactSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func validTaskDeclaration() ArtifactDeclaration {
	return ArtifactDeclaration{
		TaskID:     "task-1",
		Name:       "report.md",
		Kind:       ArtifactKindReport,
		State:      ArtifactStateHistorical,
		Source:     ArtifactSourceReport,
		Sha256:     testArtifactSHA,
		Size:       42,
		ContentRef: json.RawMessage(`{"kind":"object","provider":"minio","bucket":"b","object_key":"shared/tasks/task-1/reports/report.md","sha256":"` + testArtifactSHA + `","size":42}`),
		Provenance: json.RawMessage(`{"message_event_id":"$evt","legacy_key":"shared/reports/abc/report.md"}`),
	}
}

func validProjectDeclaration() ArtifactDeclaration {
	return ArtifactDeclaration{
		ScopeKind:    ArtifactScopeProject,
		ProjectUID:   "proj-1",
		Name:         "result.md",
		Kind:         ArtifactKindResult,
		State:        ArtifactStateHistorical,
		Source:       ArtifactSourceLegacy,
		DeclaredFlag: true,
		ContentRef:   json.RawMessage(`{"kind":"object","object_key":"projects/proj-1/result.md","sha256":"` + testArtifactSHA + `","size":42}`),
	}
}

func validRoomDeclaration() ArtifactDeclaration {
	return ArtifactDeclaration{
		ScopeKind:  ArtifactScopeRoom,
		ScopeID:    "!room:matrix-local",
		Name:       "matrix-long-message.md",
		Kind:       ArtifactKindLongMessage,
		State:      ArtifactStateHistorical,
		Source:     ArtifactSourceMatrixImport,
		Size:       42,
		ContentRef: json.RawMessage(`[{"kind":"object","object_key":"legacy/matrix/` + testArtifactSHA + `","sha256":"` + testArtifactSHA + `","size":42}]`),
		Provenance: json.RawMessage(`{"room_id":"!room:matrix-local","event_id":"$evt","mxc_uri":"mxc://server/id"}`),
	}
}

// TestValidateArtifactDeclaration_Defaults pins that a bare declaration
// keeps the 0065 column defaults (task / file / active / worker), with the
// task scope id derived from task_id — the same backfill the migration
// applies to existing rows.
func TestValidateArtifactDeclaration_Defaults(t *testing.T) {
	d := ArtifactDeclaration{TaskID: "task-1", Name: "notes.txt"}
	if err := ValidateArtifactDeclaration(d); err != nil {
		t.Fatalf("bare task declaration rejected: %v", err)
	}
	n := NormalizeArtifactDeclaration(d)
	if n.ScopeKind != ArtifactScopeTask || n.ScopeID != "task-1" {
		t.Fatalf("scope = %q/%q, want task/task-1", n.ScopeKind, n.ScopeID)
	}
	if n.Kind != ArtifactKindFile || n.State != ArtifactStateActive || n.Source != ArtifactSourceWorker {
		t.Fatalf("defaults = %q/%q/%q, want file/active/worker", n.Kind, n.State, n.Source)
	}
}

func TestValidateArtifactDeclaration_Normalizes(t *testing.T) {
	d := ArtifactDeclaration{
		ScopeKind:  " PROJECT ",
		ProjectUID: "proj-1",
		Name:       "  result.md  ",
		Kind:       " REPORT ",
		State:      " HISTORICAL ",
		Source:     " LEGACY ",
		Sha256:     strings.ToUpper(testArtifactSHA),
		Size:       7,
	}
	n := NormalizeArtifactDeclaration(d)
	if n.ScopeKind != ArtifactScopeProject || n.ScopeID != "proj-1" {
		t.Fatalf("scope = %q/%q, want project/proj-1", n.ScopeKind, n.ScopeID)
	}
	if n.Name != "result.md" || n.Kind != ArtifactKindReport || n.State != ArtifactStateHistorical || n.Source != ArtifactSourceLegacy {
		t.Fatalf("normalized = %+v", n)
	}
	if n.Sha256 != testArtifactSHA {
		t.Fatalf("sha256 = %q, want lowercase", n.Sha256)
	}
	if err := ValidateArtifactDeclaration(d); err != nil {
		t.Fatalf("normalized declaration rejected: %v", err)
	}
}

// TestValidateArtifactDeclaration_ValidScopes covers the three accepted
// scopes, including a report declared as an artifact, and the Matrix
// room-scope legacy row shape.
func TestValidateArtifactDeclaration_ValidScopes(t *testing.T) {
	cases := []struct {
		name string
		d    ArtifactDeclaration
	}{
		{"task", validTaskDeclaration()},
		{"project", validProjectDeclaration()},
		{"room", validRoomDeclaration()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateArtifactDeclaration(tc.d); err != nil {
				t.Fatalf("valid %s declaration rejected: %v", tc.name, err)
			}
		})
	}
}

func TestValidateArtifactDeclaration_Rejects(t *testing.T) {
	with := func(mut func(*ArtifactDeclaration)) ArtifactDeclaration {
		d := validTaskDeclaration()
		mut(&d)
		return d
	}
	proj := func(mut func(*ArtifactDeclaration)) ArtifactDeclaration {
		d := validProjectDeclaration()
		mut(&d)
		return d
	}
	room := func(mut func(*ArtifactDeclaration)) ArtifactDeclaration {
		d := validRoomDeclaration()
		mut(&d)
		return d
	}
	long := strings.Repeat("x", 513)
	cases := []struct {
		name string
		d    ArtifactDeclaration
		want string
	}{
		{"unknown scope_kind", with(func(d *ArtifactDeclaration) { d.ScopeKind = "workspace" }), "scope_kind"},
		{"unknown kind", with(func(d *ArtifactDeclaration) { d.Kind = "video" }), "kind"},
		{"unknown state", with(func(d *ArtifactDeclaration) { d.State = "deleted" }), "state"},
		{"empty name", with(func(d *ArtifactDeclaration) { d.Name = "  " }), "name is required"},
		{"name too long", with(func(d *ArtifactDeclaration) { d.Name = long }), "exceeds 512"},
		{"empty scope_id", room(func(d *ArtifactDeclaration) { d.ScopeID = " " }), "scope_id is required"},
		{"scope_id too long", room(func(d *ArtifactDeclaration) { d.ScopeID = "!" + strings.Repeat("r", 128) }), "scope_id is invalid"},
		{"sha256 not hex", with(func(d *ArtifactDeclaration) { d.Sha256 = "zz" }), "sha256 must be 64 hex"},
		{"negative size", with(func(d *ArtifactDeclaration) { d.Size = -1 }), "size must be >= 0"},
		{"source with space", with(func(d *ArtifactDeclaration) { d.Source = "has space" }), "source must be"},
		{"task scope missing task_id", with(func(d *ArtifactDeclaration) { d.TaskID = ""; d.ScopeID = "task-1" }), "task-scope declaration requires task_id"},
		{"task scope id mismatch", with(func(d *ArtifactDeclaration) { d.ScopeID = "task-2" }), "scope_id must equal task_id"},
		{"task_id too long", with(func(d *ArtifactDeclaration) { d.TaskID = strings.Repeat("t", 65); d.ScopeID = d.TaskID }), "task_id exceeds 64"},
		{"project scope sets task_id", proj(func(d *ArtifactDeclaration) { d.TaskID = "task-1" }), "must not set task_id"},
		{"project scope missing project_uid", proj(func(d *ArtifactDeclaration) { d.ProjectUID = ""; d.ScopeID = "proj-1" }), "requires project_uid"},
		{"project scope id mismatch", proj(func(d *ArtifactDeclaration) { d.ScopeID = "proj-2" }), "scope_id must equal project_uid"},
		{"project_uid too long", proj(func(d *ArtifactDeclaration) { d.ProjectUID = strings.Repeat("p", 27); d.ScopeID = d.ProjectUID }), "project_uid exceeds 26"},
		{"room scope sets task_id", room(func(d *ArtifactDeclaration) { d.TaskID = "task-1" }), "must not set task_id/project_uid"},
		{"room scope sets project_uid", room(func(d *ArtifactDeclaration) { d.ProjectUID = "proj-1" }), "must not set task_id/project_uid"},
		{"content_ref scalar", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`"x"`) }), "content_ref_json"},
		{"content_ref null", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`null`) }), "content_ref_json"},
		{"content_ref empty array", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`[]`) }), "must not be empty"},
		{"content_ref empty object", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`{}`) }), "must not be empty"},
		{"content_ref missing kind", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`{"sha256":"` + testArtifactSHA + `"}`) }), "kind is required"},
		{"content_ref unknown kind", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`{"kind":"s3"}`) }), "must be file|object|mfgraph|pc|external|synthetic"},
		{"content_ref bad sha256", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`{"kind":"object","sha256":"xyz"}`) }), "sha256 must be 64 hex"},
		{"content_ref negative size", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`{"kind":"object","size":-2}`) }), "size must be a non-negative integer"},
		{"content_ref absolute object_key", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`{"kind":"object","object_key":"/abs"}`) }), "object_key must be a relative safe key"},
		{"content_ref parent traversal", with(func(d *ArtifactDeclaration) {
			d.ContentRef = json.RawMessage(`{"kind":"object","object_key":"a/../b"}`)
		}), "object_key must be a relative safe key"},
		{"content_ref bad array member", with(func(d *ArtifactDeclaration) { d.ContentRef = json.RawMessage(`[{"kind":"object"},{"kind":"wrong"}]`) }), "content_ref_json[1]"},
		{"provenance scalar", with(func(d *ArtifactDeclaration) { d.Provenance = json.RawMessage(`"x"`) }), "provenance_json must be a JSON object"},
		{"provenance array", with(func(d *ArtifactDeclaration) { d.Provenance = json.RawMessage(`[]`) }), "provenance_json must be a JSON object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateArtifactDeclaration(tc.d)
			if err == nil {
				t.Fatalf("declaration accepted, want error containing %q", tc.want)
			}
			if !errors.Is(err, ErrArtifactInvalid) {
				t.Fatalf("err = %v, want ErrArtifactInvalid", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

// TestValidateArtifactDeclaration_ContentRefArrayAndEmpty covers the two
// permissive edges: an empty/NULL content_ref is allowed (a declaration may
// still resolve content), and a version array of valid refs is accepted.
func TestValidateArtifactDeclaration_ContentRefArrayAndEmpty(t *testing.T) {
	noRef := validTaskDeclaration()
	noRef.ContentRef = nil
	if err := ValidateArtifactDeclaration(noRef); err != nil {
		t.Fatalf("no content_ref rejected: %v", err)
	}
	arr := validRoomDeclaration()
	arr.ContentRef = json.RawMessage(`[{"kind":"file","scope":"task","task_id":"task-1","sha256":"` + testArtifactSHA + `","size":1},{"kind":"mfgraph","project_uid":"proj-1","snapshot_id":"snap-1","path":"files/a.md","sha256":"` + testArtifactSHA + `","size":1}]`)
	if err := ValidateArtifactDeclaration(arr); err != nil {
		t.Fatalf("content_ref array rejected: %v", err)
	}
}
