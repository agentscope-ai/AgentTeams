package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadItemsEAExportShapes(t *testing.T) {
	dir := t.TempDir()
	for i, raw := range []string{
		`{"apiVersion":"agentteams.io/v1beta1","kind":"ExternalAgentList","items":[{"metadata":{"name":"a"}},{"metadata":{"name":"b"}}]}`,
		`[{"metadata":{"name":"a"}},{"metadata":{"name":"b"}}]`,
		`{"metadata":{"name":"a"},"spec":{"role":"worker","team":"t"},"status":{}}`,
	} {
		path := filepath.Join(dir, "ea-"+string(rune('a'+i))+".json")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		items, err := loadItems(path)
		if err != nil {
			t.Fatalf("shape %d: %v", i, err)
		}
		want := 2
		if i == 2 {
			want = 1
		}
		if len(items) != want {
			t.Fatalf("shape %d: got %d items, want %d", i, len(items), want)
		}
	}
	if _, err := loadItems(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing file must error")
	}
}
