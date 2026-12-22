package task

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func pauseStateColumns(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("c%d", i)
	}
	return out
}

// TestGetTaskCarriesProjectPauseState pins the D11-compatible pause signal:
// a task reader without a project ACL grant (a worker assigned to the task)
// can still see whether the enclosing project (or one of its loops) is
// paused, so the kernel dispatch gate does not have to skip when the project
// read is ACL-hidden.
func TestGetTaskCarriesProjectPauseState(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name        string
		projStatus  string
		projSources []byte
		loops       *sqlmock.Rows
		wantStatus  string
		wantSources []string
		wantLoops   []pausedLoopView
	}{
		{
			name:        "paused project",
			projStatus:  "paused",
			projSources: []byte(`["user"]`),
			loops:       sqlmock.NewRows(pauseStateColumns(28)),
			wantStatus:  "paused",
			wantSources: []string{"user"},
		},
		{
			name:        "paused loop of an active project",
			projStatus:  "active",
			projSources: []byte(`[]`),
			loops: sqlmock.NewRows(pauseStateColumns(28)).AddRow(
				"l1", "team-1", "p1", "loop-a", "goal", []byte(`{}`), "paused", []byte(`["loop"]`),
				nil, 0, nil, 0, nil, nil, int64(1), now, now,
				"", "", "", "", "", "", "", "", "", "", "",
			),
			wantStatus: "active",
			wantLoops: []pausedLoopView{{
				ID: "l1", Name: "loop-a", PauseSources: []string{"loop"},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			h := &Handler{Store: NewStore(db), ACL: NewACLEvaluator(NewStore(db))}
			mux := http.NewServeMux()
			h.RegisterAt(mux, "/internal/v1")

			// One read for authorizeTask (D11 self-related task), one for the handler.
			spec := taskListMockSpec{
				id: "t1", title: "own assigned", assigneeType: "worker", assigneeID: "w1",
			}
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
				WillReturnRows(taskListMockRows(spec))
			mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE id = ?")).WithArgs("t1").
				WillReturnRows(taskListMockRows(spec))
			mock.ExpectQuery(regexp.QuoteMeta("FROM projects WHERE project_uid = ?")).WithArgs("p1").
				WillReturnRows(sqlmock.NewRows(pauseStateColumns(13)).AddRow(
					"p1", "P1", "team", "team-1", "P1", tc.projStatus, "human", "h1", tc.projSources,
					int64(1), now, now, []byte(`{}`),
				))
			mock.ExpectQuery(regexp.QuoteMeta("FROM loops WHERE 1=1 AND project_uid = ? AND status = ?")).WithArgs("p1", "paused", 100).
				WillReturnRows(tc.loops)

			w := httptest.NewRecorder()
			mux.ServeHTTP(w, workerTaskGetRequest("t1", "worker", "w1", "team-1"))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			got := decodeTaskView(t, w.Body.Bytes())
			if got.ProjectStatus != tc.wantStatus {
				t.Fatalf("project_status = %q, want %q", got.ProjectStatus, tc.wantStatus)
			}
			if len(got.ProjectPauseSources) != len(tc.wantSources) {
				t.Fatalf("project_pause_sources = %v, want %v", got.ProjectPauseSources, tc.wantSources)
			}
			for i := range tc.wantSources {
				if got.ProjectPauseSources[i] != tc.wantSources[i] {
					t.Fatalf("project_pause_sources = %v, want %v", got.ProjectPauseSources, tc.wantSources)
				}
			}
			if len(got.ProjectPausedLoops) != len(tc.wantLoops) {
				t.Fatalf("project_paused_loops = %+v, want %+v", got.ProjectPausedLoops, tc.wantLoops)
			}
			for i := range tc.wantLoops {
				if got.ProjectPausedLoops[i].ID != tc.wantLoops[i].ID || got.ProjectPausedLoops[i].Name != tc.wantLoops[i].Name {
					t.Fatalf("project_paused_loops = %+v, want %+v", got.ProjectPausedLoops, tc.wantLoops)
				}
				if len(got.ProjectPausedLoops[i].PauseSources) != len(tc.wantLoops[i].PauseSources) {
					t.Fatalf("paused loop sources = %v, want %v", got.ProjectPausedLoops[i].PauseSources, tc.wantLoops[i].PauseSources)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
