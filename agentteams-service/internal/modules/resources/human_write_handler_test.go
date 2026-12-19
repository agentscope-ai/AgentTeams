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

type fakeHumanNativeWriter struct {
	createdName string
	createdSpec json.RawMessage
	updatedName string
	updatedSpec json.RawMessage
	deletedName string
	err         error
}

func (f *fakeHumanNativeWriter) CreateHumanNative(_ context.Context, name string, spec json.RawMessage) (*HumanRecord, error) {
	f.createdName, f.createdSpec = name, spec
	if f.err != nil {
		return nil, f.err
	}
	return &HumanRecord{HumanUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Username: name, Document: []byte(`{"metadata":{"name":"` + name + `"},"spec":` + string(spec) + `,"status":{}}`)}, nil
}

func (f *fakeHumanNativeWriter) UpdateHumanNative(_ context.Context, name string, spec json.RawMessage) (*HumanRecord, error) {
	f.updatedName, f.updatedSpec = name, spec
	if f.err != nil {
		return nil, f.err
	}
	return &HumanRecord{HumanUID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", Username: name, Document: []byte(`{"metadata":{"name":"` + name + `"},"spec":` + string(spec) + `,"status":{}}`)}, nil
}

func (f *fakeHumanNativeWriter) DeleteHumanNative(_ context.Context, name string) error {
	f.deletedName = name
	return f.err
}

func TestHumanNativeCreateUpdateDelete(t *testing.T) {
	writer := &fakeHumanNativeWriter{}
	h := &Handler{
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		HumanWrite: writer,
	}
	rec := hServe(h, http.MethodPost, "/api/v1/humans", `{"name":"alice","displayName":"Alice","permissionLevel":2,"accessibleTeams":[],"modelAccess":null}`, managerID(), nil)
	if rec.Code != http.StatusCreated || writer.createdName != "alice" {
		t.Fatalf("create = %d name=%q body=%s", rec.Code, writer.createdName, rec.Body.String())
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(writer.createdSpec, &spec); err != nil {
		t.Fatalf("decode created spec: %v", err)
	}
	if string(spec["displayName"]) != `"Alice"` || string(spec["permissionLevel"]) != `2` {
		t.Fatalf("created spec = %s", writer.createdSpec)
	}
	rec = hServe(h, http.MethodPost, "/api/v1/humans", `{"name":"alice","permissionLevel":9}`, managerID(), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("permission invalid = %d, want 400", rec.Code)
	}
	existing := &HumanRecord{Username: "alice", Document: []byte(`{"metadata":{"name":"alice"},"spec":{"displayName":"Alice","permissionLevel":2,"note":"keep"},"status":{}}`)}
	h.Humans = &fakeHumanStore{records: []*HumanRecord{existing}}
	rec = hServe(h, http.MethodPut, "/api/v1/humans/alice", `{"displayName":"Alice2","capabilities":["external_sources"]}`, managerID(), nil)
	if rec.Code != http.StatusOK || writer.updatedName != "alice" {
		t.Fatalf("update = %d name=%q body=%s", rec.Code, writer.updatedName, rec.Body.String())
	}
	if err := json.Unmarshal(writer.updatedSpec, &spec); err != nil {
		t.Fatalf("decode updated spec: %v", err)
	}
	if string(spec["displayName"]) != `"Alice2"` || string(spec["note"]) != `"keep"` || string(spec["capabilities"]) != `["external_sources"]` {
		t.Fatalf("updated spec = %s", writer.updatedSpec)
	}
	rec = hServe(h, http.MethodDelete, "/api/v1/humans/alice", "", managerID(), nil)
	if rec.Code != http.StatusNoContent || writer.deletedName != "alice" {
		t.Fatalf("delete = %d name=%q body=%s", rec.Code, writer.deletedName, rec.Body.String())
	}
	rec = hServe(h, http.MethodPost, "/api/v1/humans", `{"name":"alice"}`, humanL2ID(), nil)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "admin/manager") {
		t.Fatalf("human create = %d %s", rec.Code, rec.Body.String())
	}
}
