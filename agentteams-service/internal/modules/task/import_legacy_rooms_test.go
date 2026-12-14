package task

import "testing"

func TestNormalizeLegacyRoomID(t *testing.T) {
	for raw, want := range map[string]string{
		"!room:matrix.local":          "!room:matrix.local",
		"room:!room:matrix.local":     "!room:matrix.local",
		"matrix:!room:matrix.local":   "!room:matrix.local",
		"  ROOM:!room:matrix.local  ": "!room:matrix.local",
		"not-a-room":                  "",
		"!missing-server":             "",
		"":                            "",
	} {
		if got := normalizeLegacyRoomID(raw); got != want {
			t.Errorf("normalizeLegacyRoomID(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestPreviewLegacyRooms(t *testing.T) {
	meta := map[string]any{
		"project_room_id": "room:!p:matrix.local",
		"source_room_id":  "!source:matrix.local",
		"tasks": []any{
			map[string]any{"task_id": "t1", "room_id": "matrix:!t1:matrix.local"},
			map[string]any{"task_id": "t2", "room_id": "!t1:matrix.local"},
			map[string]any{"task_id": "t3"},
		},
	}
	rep := previewLegacyRooms(meta)
	if rep.ProjectRoom != "!p:matrix.local" || rep.Bound != 2 {
		t.Fatalf("preview = %+v", rep)
	}
	if len(rep.TaskRooms) != 1 || rep.TaskRooms[0] != "!t1:matrix.local" {
		t.Fatalf("task rooms = %v", rep.TaskRooms)
	}
}

func TestValidateLegacyRoomPrefixes(t *testing.T) {
	meta := map[string]any{
		"project_id":      "p1",
		"project_room_id": "room:!p:matrix.local",
		"tasks":           []any{map[string]any{"task_id": "t1", "status": "done", "room_id": "matrix:!t1:matrix.local"}},
	}
	rep := ValidateLegacyProject(meta, "p1")
	for _, e := range rep.Errors {
		if e.Code == "V6" {
			t.Fatalf("prefixed room rejected: %+v", e)
		}
	}
}
