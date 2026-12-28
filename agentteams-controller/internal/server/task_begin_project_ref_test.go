package server

import (
	"context"
	"path"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// TestTaskExecutionAdmissionAcceptsProjectKeyAndUID pins the project
// membership gate when project_key != project_uid (R3): the task document may
// address the project by its legacy key or by the canonical uid, and the
// service project view exposes both (project_uid + project_key). A legacy
// object-store document (project_id only) still matches by its own identity;
// a document that names a different project is rejected.
func TestTaskExecutionAdmissionAcceptsProjectKeyAndUID(t *testing.T) {
	const key = "r185-e2e-kernel-20261222"
	const uid = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	taskKey := path.Join("teams", "t", "shared", "tasks", "tid", "meta.json")

	cases := []struct {
		name        string
		projectPath string
		projectDoc  string
		taskProject string
		want        int
	}{
		{
			name:        "service view matched by legacy key",
			projectPath: path.Join("teams", "t", "shared", "projects", key, "meta.json"),
			projectDoc:  `{"project_uid":"` + uid + `","project_key":"` + key + `","status":"active"}`,
			taskProject: key,
			want:        0,
		},
		{
			name:        "service view matched by canonical uid",
			projectPath: path.Join("teams", "t", "shared", "projects", uid, "meta.json"),
			projectDoc:  `{"project_uid":"` + uid + `","project_key":"` + key + `","status":"active"}`,
			taskProject: uid,
			want:        0,
		},
		{
			name:        "legacy document matches project_id",
			projectPath: path.Join("teams", "t", "shared", "projects", key, "meta.json"),
			projectDoc:  `{"project_id":"` + key + `","status":"active"}`,
			taskProject: key,
			want:        0,
		},
		{
			name:        "legacy document naming another project is rejected",
			projectPath: path.Join("teams", "t", "shared", "projects", key, "meta.json"),
			projectDoc:  `{"project_id":"some-other-project","status":"active"}`,
			taskProject: key,
			want:        409,
		},
		{
			name:        "service view inactive is rejected",
			projectPath: path.Join("teams", "t", "shared", "projects", key, "meta.json"),
			projectDoc:  `{"project_uid":"` + uid + `","project_key":"` + key + `","status":"paused"}`,
			taskProject: key,
			want:        409,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := ossfake.NewMemory()
			if err := store.PutObject(context.Background(), tc.projectPath, []byte(tc.projectDoc)); err != nil {
				t.Fatal(err)
			}
			h := &ProjectHandler{oss: store}
			status, _ := h.taskExecutionAdmissionFailure(context.Background(), taskKey, map[string]any{
				"task_id":    "tid",
				"project_id": tc.taskProject,
			})
			if status != tc.want {
				t.Fatalf("admission status = %d, want %d", status, tc.want)
			}
		})
	}
}
