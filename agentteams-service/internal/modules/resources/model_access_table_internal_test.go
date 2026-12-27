package resources

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

// fakeMATStore is the minimal ModelAccessTableStore for the internal read
// handler tests.
type fakeMATStore struct {
	records map[string]*ModelAccessTableRecord
	err     error
}

func (f *fakeMATStore) ListModelAccessTables(context.Context) ([]*ModelAccessTableRecord, error) {
	if f.err != nil {
		return nil, f.err
	}
	names := make([]string, 0, len(f.records))
	for name := range f.records {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*ModelAccessTableRecord, 0, len(names))
	for _, name := range names {
		out = append(out, f.records[name])
	}
	return out, nil
}

func (f *fakeMATStore) GetModelAccessTable(_ context.Context, name string) (*ModelAccessTableRecord, error) {
	if f.err != nil {
		return nil, f.err
	}
	rec, ok := f.records[name]
	if !ok {
		return nil, ErrNotFound
	}
	return rec, nil
}

func newMATInternalTestRecord(t *testing.T, name, specJSON string) *ModelAccessTableRecord {
	t.Helper()
	doc, err := modelAccessTableDocumentWithSpec(nil, name, 1, "01ARZ3NDEKTSV4RRFFQ69G5FAV", json.RawMessage(specJSON))
	if err != nil {
		t.Fatalf("document: %v", err)
	}
	return &ModelAccessTableRecord{TableUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Name: name, Document: doc}
}

func TestModelAccessTableInternalRead(t *testing.T) {
	store := &fakeMATStore{records: map[string]*ModelAccessTableRecord{
		"shared": newMATInternalTestRecord(t, "shared", `{"main":{"entries":[{"provider":"openai","model":"gpt-x"}]}}`),
	}}
	h := &ModelAccessTableInternalHandler{Store: store}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/model-access-tables/{name}", h.GetHTTP())

	do := func(name string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/model-access-tables/"+name, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	rec := do("shared")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	// The internal response is the public table shape the controller decodes.
	var got struct {
		Name string `json:"name"`
		Main *struct {
			Entries []struct{ Provider, Model string } `json:"entries"`
		} `json:"main"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Name != "shared" || got.Main == nil || len(got.Main.Entries) != 1 || got.Main.Entries[0].Model != "gpt-x" {
		t.Fatalf("response = %s", rec.Body.String())
	}

	if rec := do("missing"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestModelAccessTableInternalReadErrors(t *testing.T) {
	t.Run("store failure is a 500 without leaking internals", func(t *testing.T) {
		h := &ModelAccessTableInternalHandler{Store: &fakeMATStore{err: errors.New("db password=secret")}}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /internal/v1/model-access-tables/{name}", h.GetHTTP())
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/model-access-tables/shared", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		if body := rec.Body.String(); strings.Contains(body, "secret") {
			t.Fatalf("error leaked internals: %s", body)
		}
	})

	t.Run("empty name is a 400", func(t *testing.T) {
		h := &ModelAccessTableInternalHandler{Store: &fakeMATStore{}}
		req := httptest.NewRequest(http.MethodGet, "/internal/v1/model-access-tables/", nil)
		rec := httptest.NewRecorder()
		h.GetHTTP()(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestModelAccessTableInternalList(t *testing.T) {
	store := &fakeMATStore{records: map[string]*ModelAccessTableRecord{
		"shared": newMATInternalTestRecord(t, "shared", `{"main":{"entries":[{"provider":"openai","model":"gpt-x"}]}}`),
		"other":  newMATInternalTestRecord(t, "other", `{"spawn":{"entries":[]}}`),
	}}
	h := &ModelAccessTableInternalHandler{Store: store}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/v1/model-access-tables", h.ListHTTP())
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/model-access-tables", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Tables []struct {
			Name string `json:"name"`
		} `json:"tables"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Total != 2 || len(got.Tables) != 2 || got.Tables[0].Name != "other" || got.Tables[1].Name != "shared" {
		t.Fatalf("list response = %s", rec.Body.String())
	}
}
