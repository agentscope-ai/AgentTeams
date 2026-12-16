package modelcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
)

type fakeReader struct {
	snapshot *Snapshot
	err      error
	query    Query
	calls    int
}

func (f *fakeReader) Snapshot(_ context.Context, q Query) (*Snapshot, error) {
	f.calls++
	f.query = q
	if f.err != nil {
		return nil, f.err
	}
	return f.snapshot, nil
}

func handlerForTest(reader Reader) *Handler {
	return &Handler{
		Store: reader,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func handlerCall(t *testing.T, h *Handler, target string, caller *identity.Identity, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if caller != nil {
		req = req.WithContext(identity.WithIdentity(req.Context(), caller))
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	h.ListHTTP().ServeHTTP(rec, req)
	return rec
}

func testAdminIdentity() *identity.Identity {
	return &identity.Identity{Role: identity.RoleAdmin, Username: "admin"}
}

func TestHandlerRequiresIdentity(t *testing.T) {
	reader := &fakeReader{snapshot: &Snapshot{}}
	rec := handlerCall(t, handlerForTest(reader), RoutePrefix, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if reader.calls != 0 {
		t.Fatalf("reader calls = %d, want 0", reader.calls)
	}
	if !strings.Contains(rec.Body.String(), `"unauthenticated"`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

func TestHandlerEmptyCatalog(t *testing.T) {
	reader := &fakeReader{snapshot: &Snapshot{}}
	rec := handlerCall(t, handlerForTest(reader), RoutePrefix, testAdminIdentity(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`"schemaVersion":1`,
		`"kind":"agentteams.model-catalog"`,
		`"version":""`,
		`"catalog":null`,
		`"templates":[]`,
		`"entries":[]`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("empty response missing %s: %s", want, body)
		}
	}
	if rec.Header().Get("ETag") == "" {
		t.Fatal("empty catalog response has no ETag")
	}
	if rec.Header().Get("Cache-Control") != httputil.ETagCacheControl {
		t.Fatalf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
}

func TestHandlerQueryFiltersAndETag(t *testing.T) {
	_, byID := loadSeedForTest(t)
	tpl := byID["qwen/qwen3.8-max"]
	templateID := tpl.ID
	entry := Descriptor{
		Provider:   "higress",
		Model:      "qwen3.8-max",
		TemplateID: &templateID,
		Provenance: json.RawMessage(`{}`),
	}
	reader := &fakeReader{snapshot: &Snapshot{
		Catalog:   &CatalogMeta{CatalogVersion: "2026.12.16.1"},
		Templates: []Template{tpl},
		Entries:   []Descriptor{entry},
	}}
	h := handlerForTest(reader)
	target := RoutePrefix + "?provider=higress&model=qwen3.8-max&templateId=qwen%2Fqwen3.8-max"
	rec := handlerCall(t, h, target, testAdminIdentity(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if reader.query.Provider != "higress" || reader.query.Model != "qwen3.8-max" ||
		reader.query.TemplateID != "qwen/qwen3.8-max" {
		t.Fatalf("query = %+v", reader.query)
	}
	var out ListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if out.SchemaVersion != 1 || out.Kind != ResponseKind || out.Version != "2026.12.16.1" {
		t.Fatalf("envelope = %+v", out)
	}
	if len(out.Templates) != 1 || out.Templates[0].ID != tpl.ID || len(out.Entries) != 1 {
		t.Fatalf("payload = %+v", out)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("ETag missing")
	}
	notModified := handlerCall(t, h, target, testAdminIdentity(), map[string]string{"If-None-Match": etag})
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d body=%s", notModified.Code, notModified.Body.String())
	}
	if notModified.Body.Len() != 0 {
		t.Fatalf("304 body = %q", notModified.Body.String())
	}
}

func TestHandlerRejectsOversizedFilter(t *testing.T) {
	reader := &fakeReader{snapshot: &Snapshot{}}
	rec := handlerCall(t, handlerForTest(reader),
		RoutePrefix+"?provider="+strings.Repeat("p", maxProviderLen+1),
		testAdminIdentity(), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if reader.calls != 0 {
		t.Fatalf("reader calls = %d, want 0", reader.calls)
	}
	var envelope httputil.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if envelope.Code != httputil.CodeInvalidRequest {
		t.Fatalf("error code = %q", envelope.Code)
	}
}

func TestHandlerStoreFailureIsInternal(t *testing.T) {
	reader := &fakeReader{err: errors.New("database unavailable")}
	rec := handlerCall(t, handlerForTest(reader), RoutePrefix, testAdminIdentity(), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "database unavailable") {
		t.Fatalf("internal error leaked: %s", rec.Body.String())
	}
	var envelope httputil.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Code != httputil.CodeInternal {
		t.Fatalf("error envelope = %+v, %v", envelope, err)
	}
}
