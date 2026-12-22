package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

var errActiveTaskRoom = errors.New("cancel or finish the task before permanently deleting its files")

type roomCleanupTask struct {
	Attempts map[string]struct {
		ID       string `json:"task_id"`
		ReworkTo string `json:"rework_to"`
	} `json:"task_attempts"`
	Nodes []struct {
		ID string `json:"task_id"`
	} `json:"tasks"`
	ID          string `json:"task_id"`
	MainID      string `json:"main_task_id"`
	Room        string `json:"room_id"`
	Status      string `json:"status"`
	Kind        string `json:"task_kind"`
	CompletedAt string `json:"completed_at"`
}

// A rework preserves old execution records verbatim. Only trust retirement
// recorded on the terminal parent in the same room, never a child flag.
func roomTaskSettled(task roomCleanupTask, records map[string]roomCleanupTask) bool {
	if taskStatusIsTerminal(task.Status) {
		return true
	}
	parent, ok := records[task.MainID]
	if !ok || task.Kind != "execution" || parent.Kind != "main" || parent.ID != task.MainID || !taskStatusIsTerminal(parent.Status) || parent.Room == "" || parent.Room != task.Room {
		return false
	}
	attempt, ok := parent.Attempts[task.ID]
	if !ok || attempt.ID != task.ID || !isSafeTaskID(attempt.ReworkTo) || attempt.ReworkTo == task.ID {
		return false
	}
	for _, n := range parent.Nodes {
		if n.ID == task.ID {
			return false
		}
	}
	return true
}

// Resolve scopes from the task records' room bindings. Room metadata and caller
// arguments alone cannot select a directory for deletion.
func taskRoomDirectories(ctx context.Context, store oss.StorageClient, room, team string) ([]string, error) {
	if store == nil {
		return nil, errors.New("task storage is unavailable")
	}
	if team != "" && !coordinationStorageTeamSafe(team) {
		return nil, errors.New("invalid task storage team")
	}
	root := "shared/tasks/"
	if team != "" {
		root = "teams/" + team + "/" + root
	}
	records, err := readRoomTasks(ctx, store, root)
	if err != nil {
		return nil, err
	}
	mainTasks := make(map[string]bool)
	for id, task := range records {
		if strings.TrimPrefix(task.Room, "room:") == room {
			mainTasks[id] = true
		}
	}
	dirs := make([]string, 0, len(mainTasks))
	for id, task := range records {
		if !mainTasks[id] && !mainTasks[task.MainID] {
			continue
		}
		if id != task.ID {
			return nil, errors.New("task room binding does not match its storage directory")
		}
		if !roomTaskSettled(task, records) {
			return nil, errActiveTaskRoom
		}
		dirs = append(dirs, root+id+"/")
	}
	sort.Strings(dirs)
	return dirs, nil
}

func readRoomTasks(ctx context.Context, store oss.StorageClient, root string) (map[string]roomCleanupTask, error) {
	entries, err := store.ListObjects(ctx, root)
	if err != nil {
		return nil, err
	}
	records := make(map[string]roomCleanupTask)
	seen := make(map[string]bool)
	for _, entry := range entries {
		id, _, dir := strings.Cut(entry, "/")
		if !dir || !isSafeTaskID(id) || seen[id] {
			continue
		}
		seen[id] = true
		body, err := store.GetObject(ctx, root+id+"/meta.json")
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var task roomCleanupTask
		if err := json.Unmarshal(body, &task); err != nil {
			return nil, fmt.Errorf("read task binding: %w", err)
		}
		records[id] = task
	}
	return records, nil
}

// Keep every task binding until the payload sweeps have succeeded. If a sweep
// fails, a retry of the archived room can still resolve the same directories.
func clearTaskRoomDirectories(ctx context.Context, store oss.StorageClient, dirs []string) error {
	for _, dir := range dirs {
		entries, err := store.ListObjects(ctx, dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry == "meta.json" {
				continue
			}
			if strings.HasSuffix(entry, "/") && entry != "" {
				err = store.DeletePrefix(ctx, dir+entry)
			} else {
				err = store.DeleteObject(ctx, dir+entry)
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		for _, marker := range []string{dir, strings.TrimSuffix(dir, "/")} {
			if err := store.DeleteObject(ctx, marker); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	for _, dir := range dirs {
		if err := store.DeleteObject(ctx, dir+"meta.json"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
