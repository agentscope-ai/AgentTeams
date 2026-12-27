package resources

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeCountsStore struct{ counts StatusCounts }

func (f fakeCountsStore) ResourceCounts(context.Context) (StatusCounts, error) {
	return f.counts, nil
}

func TestStatusCountsHandler(t *testing.T) {
	h := &StatusCountsHandler{Store: fakeCountsStore{counts: StatusCounts{TotalWorkers: 36, TotalTeams: 7, TotalHumans: 5}}}
	rec := httptest.NewRecorder()
	h.CountsHTTP()(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/status/counts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got StatusCounts
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got != (StatusCounts{TotalWorkers: 36, TotalTeams: 7, TotalHumans: 5}) {
		t.Fatalf("counts = %+v", got)
	}
}

type errCountsStore struct{}

func (errCountsStore) ResourceCounts(context.Context) (StatusCounts, error) {
	return StatusCounts{}, errors.New("db down")
}

func TestStatusCountsHandlerStoreErrorIs500(t *testing.T) {
	h := &StatusCountsHandler{Store: errCountsStore{}}
	rec := httptest.NewRecorder()
	h.CountsHTTP()(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/status/counts", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rec.Code, rec.Body.String())
	}
}
