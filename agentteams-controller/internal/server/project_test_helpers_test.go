package server

import (
	"encoding/json"
	"context"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newProjectTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1beta1 scheme: %v", err)
	}
	return scheme
}

func newProjectTestHandler(t *testing.T, store *ossfake.Memory, teams ...*v1beta1.Team) *TaskHandler {
	t.Helper()
	objs := make([]runtime.Object, 0, len(teams))
	for _, tm := range teams {
		objs = append(objs, tm)
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(objs...).Build()
	var o oss.StorageClient = store
	h := NewTaskHandler(k8s, "default", o)
	backend, err := NewTaskStateBackend("file", o, nil)
	if err != nil {
		t.Fatalf("file task state backend: %v", err)
	}
	h.taskState = backend
	return h
}

// stubTaskForgeReader is a TaskForgeReader test double.
type stubTaskForgeReader struct {
	project          []byte
	task             []byte
	rooms            []byte
	events           []byte
	history          []byte
	projectErr       error
	taskErr          error
	roomsErr         error
	eventsErr        error
	historyErr       error
	projectCalls     int
	taskCalls        int
	roomsCalls       int
	eventsCalls      int
	historyCalls     int
	lastUID          string
	lastTask         string
	lastRoomsUID     string
	lastEventsUID    string
	lastEventsLimit  int
	lastEventsCursor string
	lastHistoryUID   string
}

func (s *stubTaskForgeReader) GetProjectMeta(_ context.Context, uid string) ([]byte, error) {
	s.projectCalls++
	s.lastUID = uid
	return s.project, s.projectErr
}

func (s *stubTaskForgeReader) GetTaskMeta(_ context.Context, id string) ([]byte, error) {
	s.taskCalls++
	s.lastTask = id
	return s.task, s.taskErr
}

func (s *stubTaskForgeReader) GetProjectRooms(_ context.Context, uid string) ([]byte, error) {
	s.roomsCalls++
	s.lastRoomsUID = uid
	return s.rooms, s.roomsErr
}

func (s *stubTaskForgeReader) PutProjectRoom(_ context.Context, _ string, _ []byte) (int, []byte, error) {
	return 200, nil, nil
}

func (s *stubTaskForgeReader) DeleteProjectRoom(_ context.Context, _ string, _ string) (int, []byte, error) {
	return 200, nil, nil
}

func (s *stubTaskForgeReader) GetProjectEvents(_ context.Context, uid string, limit int, cursor string) ([]byte, error) {
	s.eventsCalls++
	s.lastEventsUID = uid
	s.lastEventsLimit = limit
	s.lastEventsCursor = cursor
	return s.events, s.eventsErr
}

func (s *stubTaskForgeReader) GetProjectHistory(_ context.Context, uid string) ([]byte, error) {
	s.historyCalls++
	s.lastHistoryUID = uid
	return s.history, s.historyErr
}

func putProject(store *ossfake.Memory, key string, meta map[string]any) {
	data, _ := json.Marshal(meta)
	_ = store.PutObject(context.Background(), key, data)
}
