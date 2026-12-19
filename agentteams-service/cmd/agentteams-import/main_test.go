package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckLoopInventory(t *testing.T) {
	if err := checkLoopInventory(nil, false); err != nil {
		t.Fatalf("empty inventory should pass: %v", err)
	}
	items := []json.RawMessage{json.RawMessage(`{"metadata":{"name":"daily-report"},"spec":{"taskID":"task-1","teamName":"ops","loopType":"cron"}}`)}
	err := checkLoopInventory(items, false)
	if err == nil || !strings.Contains(err.Error(), "daily-report(task=task-1, team=ops, type=cron)") {
		t.Fatalf("non-empty inventory must fail with summary, got %v", err)
	}
	if err := checkLoopInventory(items, true); err != nil {
		t.Fatalf("explicit allow should pass: %v", err)
	}
}

func TestLoadItemsLoopShapes(t *testing.T) {
	dir := t.TempDir()
	for i, raw := range []string{
		`{"items":[{"metadata":{"name":"a"}}]}`,
		`[{"metadata":{"name":"a"}}]`,
		`{"metadata":{"name":"a"}}`,
	} {
		path := filepath.Join(dir, "loops-"+string(rune('a'+i))+".json")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		items, err := loadItems(path)
		if err != nil {
			t.Fatalf("shape %d: %v", i, err)
		}
		if len(items) != 1 {
			t.Fatalf("shape %d: got %d items, want 1", i, len(items))
		}
	}
}
