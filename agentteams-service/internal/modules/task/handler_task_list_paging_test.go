package task

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// TestTaskListOffsetPagination makes the adapter's >200-row path concrete:
// the list endpoint returns one bounded page plus next_offset until the final
// page has fewer rows than the effective limit.
func TestTaskListOffsetPagination(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	type response struct {
		Tasks      []taskView `json:"tasks"`
		NextOffset *int       `json:"next_offset"`
	}

	expectProjectRow(mock, "p1")
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND project_uid = ? ORDER BY updated_at DESC, id DESC LIMIT ?")).
		WithArgs("p1", 2).
		WillReturnRows(taskListMockRows(
			taskListMockSpec{id: "t1", title: "one"},
			taskListMockSpec{id: "t2", title: "two"},
		))

	first := httptest.NewRecorder()
	mux.ServeHTTP(first, taskListRequest("?project_uid=p1&limit=2", "system", "svc", ""))
	if first.Code != http.StatusOK {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	var page1 response
	if err := json.Unmarshal(first.Body.Bytes(), &page1); err != nil {
		t.Fatalf("decode first page: %v", err)
	}
	if len(page1.Tasks) != 2 || page1.NextOffset == nil || *page1.NextOffset != 2 {
		t.Fatalf("first page=%s", first.Body.String())
	}

	expectProjectRow(mock, "p1")
	mock.ExpectQuery(regexp.QuoteMeta("FROM tasks WHERE 1=1 AND project_uid = ? ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?")).
		WithArgs("p1", 2, 2).
		WillReturnRows(taskListMockRows(taskListMockSpec{id: "t3", title: "three"}))

	second := httptest.NewRecorder()
	mux.ServeHTTP(second, taskListRequest("?project_uid=p1&limit=2&offset=2", "system", "svc", ""))
	if second.Code != http.StatusOK {
		t.Fatalf("second status=%d body=%s", second.Code, second.Body.String())
	}
	var page2 response
	if err := json.Unmarshal(second.Body.Bytes(), &page2); err != nil {
		t.Fatalf("decode second page: %v", err)
	}
	if len(page2.Tasks) != 1 || page2.NextOffset != nil {
		t.Fatalf("second page=%s", second.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTaskListRejectsInvalidOffset(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handler{Store: NewStore(db)}
	mux := http.NewServeMux()
	h.RegisterAt(mux, "/internal/v1")

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, taskListRequest("?project_uid=p1&offset=-1", "system", "svc", ""))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
}
