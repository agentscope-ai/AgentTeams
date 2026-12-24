package resources

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"
)

// fakeTeamNativeWriter records the native Team write calls.
type fakeTeamNativeWriter struct {
	updatedName string
	updatedSpec json.RawMessage
	err         error
}

func (f *fakeTeamNativeWriter) CreateTeamNative(_ context.Context, slug string, spec json.RawMessage, _ ...string) (*TeamRecord, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &TeamRecord{Slug: slug, Document: []byte(`{"metadata":{"name":"` + slug + `"},"spec":` + string(spec) + `}`)}, nil
}

func (f *fakeTeamNativeWriter) UpdateTeamNative(_ context.Context, slug string, spec json.RawMessage) (*TeamRecord, error) {
	f.updatedName, f.updatedSpec = slug, spec
	if f.err != nil {
		return nil, f.err
	}
	return &TeamRecord{Slug: slug, Document: []byte(`{"metadata":{"name":"` + slug + `"},"spec":` + string(spec) + `}`)}, nil
}

func (f *fakeTeamNativeWriter) DeleteTeamNative(_ context.Context, _ string) error {
	return f.err
}

func newTeamWriteHandler(writer *fakeTeamNativeWriter, records ...*TeamRecord) *Handler {
	return &Handler{
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Teams:     &fakeTeamStore{records: records},
		TeamWrite: writer,
	}
}

func teamWriteRecord() *TeamRecord {
	return &TeamRecord{
		Slug:     "alpha",
		Document: []byte(`{"metadata":{"name":"alpha"},"spec":{"workerMembers":[{"name":"leader","role":"team_leader"}]}}`),
	}
}

// TestTeamNativeUpdatePersistsExternalAgentMembers: the roster is part of the
// update whitelist and lands in the persisted spec without touching the other
// fields.
func TestTeamNativeUpdatePersistsExternalAgentMembers(t *testing.T) {
	writer := &fakeTeamNativeWriter{}
	h := newTeamWriteHandler(writer, teamWriteRecord())
	rec := hServe(h, http.MethodPut, "/api/v1/teams/alpha",
		`{"externalAgentMembers":[{"name":"ext-w","role":"worker"},{"name":"ext-a","role":"assistant"}]}`,
		adminID(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d body=%s", rec.Code, rec.Body.String())
	}
	if writer.updatedName != "alpha" {
		t.Fatalf("updated name = %q", writer.updatedName)
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(writer.updatedSpec, &spec); err != nil {
		t.Fatalf("decode spec: %v", err)
	}
	if got := string(spec["externalAgentMembers"]); got != `[{"name":"ext-w","role":"worker"},{"name":"ext-a","role":"assistant"}]` {
		t.Fatalf("externalAgentMembers = %s", got)
	}
	if got := string(spec["workerMembers"]); got != `[{"name":"leader","role":"team_leader"}]` {
		t.Fatalf("workerMembers changed: %s", got)
	}
}

// TestTeamNativeUpdateRejectsBadExternalAgentMembers: shape errors fail before
// any write.
func TestTeamNativeUpdateRejectsBadExternalAgentMembers(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty name", `{"externalAgentMembers":[{"name":"","role":"worker"}]}`},
		{"duplicate", `{"externalAgentMembers":[{"name":"ext-w","role":"worker"},{"name":"ext-w","role":"worker"}]}`},
		{"invalid role", `{"externalAgentMembers":[{"name":"ext-w","role":"owner"}]}`},
		{"collides with workerMembers", `{"externalAgentMembers":[{"name":"leader","role":"worker"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writer := &fakeTeamNativeWriter{}
			h := newTeamWriteHandler(writer, teamWriteRecord())
			rec := hServe(h, http.MethodPut, "/api/v1/teams/alpha", tc.body, adminID(), nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if writer.updatedSpec != nil {
				t.Fatalf("spec was written despite validation failure: %s", writer.updatedSpec)
			}
		})
	}
}
