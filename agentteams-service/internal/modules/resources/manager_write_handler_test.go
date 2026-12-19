package resources

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

type fakeManagerNativeWriter struct {
	createdName string
	createdSpec json.RawMessage
	updatedName string
	updatedSpec json.RawMessage
	err         error
}

func (f *fakeManagerNativeWriter) CreateManager(_ context.Context, name string, spec json.RawMessage) (*ManagerRecord, error) {
	f.createdName, f.createdSpec = name, spec
	if f.err != nil {
		return nil, f.err
	}
	return &ManagerRecord{ManagerUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Name: name, Document: []byte(`{"metadata":{"name":"` + name + `"},"spec":{"model":"m1","runtime":"qwenpaw"},"status":{}}`)}, nil
}

func (f *fakeManagerNativeWriter) UpdateManager(_ context.Context, name string, spec json.RawMessage) (*ManagerRecord, error) {
	f.updatedName, f.updatedSpec = name, spec
	if f.err != nil {
		return nil, f.err
	}
	return &ManagerRecord{ManagerUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Name: name, Document: []byte(`{"metadata":{"name":"` + name + `"},"spec":` + string(spec) + `,"status":{}}`)}, nil
}

func TestManagerNativeCreate(t *testing.T) {
	writer := &fakeManagerNativeWriter{}
	h := &Handler{
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		ManagerWrite: writer,
	}
	rec := hServe(h, http.MethodPost, "/api/v1/managers", `{"name":"default","model":"m1","approvalMode":"ask","skills":["s1"],"state":"Running"}`, managerID(), nil)
	if rec.Code != http.StatusCreated || writer.createdName != "default" {
		t.Fatalf("create = %d name=%q body=%s", rec.Code, writer.createdName, rec.Body.String())
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(writer.createdSpec, &spec); err != nil {
		t.Fatalf("decode created spec: %v", err)
	}
	if string(spec["model"]) != `"m1"` || string(spec["approvalMode"]) != `"ask"` || string(spec["state"]) != `"Running"` {
		t.Fatalf("created spec = %s", writer.createdSpec)
	}
	rec = hServe(h, http.MethodPost, "/api/v1/managers", `{"name":"default"}`, managerID(), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing model = %d, want 400", rec.Code)
	}
	rec = hServe(h, http.MethodPost, "/api/v1/managers", `{"name":"default","model":"m1"}`, humanL2ID(), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("human create = %d, want 403", rec.Code)
	}
}

func TestManagerNativeUpdatePreservesCRFields(t *testing.T) {
	existing := &ManagerRecord{
		ManagerUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		Name:       "default",
		Document: []byte(`{
			"metadata":{"name":"default"},
			"spec":{"model":"m1","soul":"keep-soul","agents":"keep-agents","skills":["s1"],"env":{"OLD":"1"}},
			"status":{"phase":"Running"}
		}`),
	}
	writer := &fakeManagerNativeWriter{}
	h := &Handler{
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		Managers:     &fakeManagerStore{records: []*ManagerRecord{existing}},
		ManagerWrite: writer,
	}
	rec := hServe(h, http.MethodPut, "/api/v1/managers/default", `{"model":"m2","env":{"NEW":"2"},"approvalMode":"allow"}`, managerID(), nil)
	if rec.Code != http.StatusOK || writer.updatedName != "default" {
		t.Fatalf("update = %d name=%q body=%s", rec.Code, writer.updatedName, rec.Body.String())
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(writer.updatedSpec, &spec); err != nil {
		t.Fatalf("decode updated spec: %v", err)
	}
	if string(spec["model"]) != `"m2"` || string(spec["soul"]) != `"keep-soul"` ||
		string(spec["agents"]) != `"keep-agents"` || string(spec["env"]) != `{"NEW":"2"}` {
		t.Fatalf("updated spec = %s", writer.updatedSpec)
	}
	rec = hServe(h, http.MethodPut, "/api/v1/managers/default", `{"env":{"AGENTTEAMS_MANAGER_NAME":"x"}}`, managerID(), nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "controlled by the system") {
		t.Fatalf("reserved env = %d %s", rec.Code, rec.Body.String())
	}
	rec = hServe(h, http.MethodPut, "/api/v1/managers/missing", `{"model":"m2"}`, managerID(), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing update = %d, want 404", rec.Code)
	}
}
