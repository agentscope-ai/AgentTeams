package service

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
)

// TopicRuntimes covers the shared private-room and session cleanup protocol.
func TopicRuntimes() []string {
	return []string{backend.RuntimeAntigravity, backend.RuntimeQwenChatGPT, backend.RuntimeDSHChatGPT, backend.RuntimeQoderSubscription, backend.RuntimeChatGPT, backend.RuntimeCodex, backend.RuntimeQwenPaw, backend.RuntimeHermes,
		backend.RuntimeClaudeCode, backend.RuntimeDeepSeekHarness, backend.RuntimeOpenHuman}
}

// PurgeTopic removes one retired room from the Worker delivery ledger. Both
// message and result keys are opaque hashes, so verify ownership from the
// stored input before deleting anything. Remove that input last for retries.
func (s *WorkerMatrixStore) PurgeTopic(ctx context.Context, name, room string) error {
	if !strings.HasPrefix(room, "!") {
		return ErrWorkerStateInvalid
	}
	prefix, err := workerMatrixPrefix(name)
	if err != nil {
		return err
	}
	dir := prefix + "/runtime/matrix/events/"
	files, err := s.Storage.ListObjects(ctx, dir)
	if err != nil {
		return err
	}
	keys := map[string]string{}
	for _, file := range files {
		if !strings.HasSuffix(file, ".json") {
			continue
		}
		k := strings.TrimSuffix(file, ".json")
		in, e := s.Input(ctx, name, k)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		if in.RoomID == room {
			keys[k] = in.EventID
		}
	}
	state, etag, err := s.Load(ctx, name)
	if err != nil {
		return err
	}
	_, tracked := state.Rooms[room]
	match := func(k string) bool { _, ok := keys[k]; return ok }
	if tracked || slices.ContainsFunc(state.Pending, match) || slices.ContainsFunc(state.GroupControls, match) {
		delete(state.Rooms, room)
		state.Pending = slices.DeleteFunc(state.Pending, match)
		state.GroupControls = slices.DeleteFunc(state.GroupControls, match)
		if _, _, err = s.commit(ctx, state, etag); err != nil {
			return err
		}
	}
	for k, event := range keys {
		// A runtime switch may leave descriptors in more than one namespace.
		for _, runtime := range TopicRuntimes() {
			session := prefix + "/runtime/sessions/" + runtime + "/" + WorkerMessageSessionKey(prefix, room, event) + ".json"
			if err = s.Storage.DeleteObject(ctx, session); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err = s.Storage.DeletePrefix(ctx, prefix+"/runtime/matrix/results/"+k+"/"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err = s.Storage.DeleteObject(ctx, dir+k+".json"); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
