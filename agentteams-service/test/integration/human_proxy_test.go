//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

// TestHumanProxyWriteThrough: the controller response is mirrored into the
// humans projection, reads agree with it, and a controller delete records a
// tombstone that hides the human.
func TestHumanProxyWriteThrough(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, q := range []string{"DELETE FROM human_teams", "DELETE FROM human_workers", "DELETE FROM human_deletions", "DELETE FROM humans"} {
		if _, err := h.res.ExecContext(ctx, q); err != nil {
			t.Fatalf("cleanup %q: %v", q, err)
		}
	}

	resp := resources.HumanResponse{
		Name: "proxy-human", DisplayName: "Proxy Human", Phase: "Active",
		PermissionLevel: 2, SystemAdmin: true, InitialPassword: "one-shot",
		AccessibleTeams: []string{"team-a"},
		ModelAccess:     &resources.ModelAccessSpec{Scopes: []resources.ModelAccessScope{{Role: "worker", Table: "tab-1"}}},
	}
	body, _ := json.Marshal(resp)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer controller.Close()

	proxy := &resources.HumanProxy{Store: h.store, ControllerURL: controller.URL}

	post := httptest.NewRequest(http.MethodPost, "/api/v1/humans", strings.NewReader(`{"name":"proxy-human"}`))
	rec := httptest.NewRecorder()
	proxy.CreateHTTP().ServeHTTP(rec, post)
	if rec.Code != http.StatusOK || rec.Body.String() != string(body) {
		t.Fatalf("create = %d %q", rec.Code, rec.Body.String())
	}
	got, err := h.store.GetHumanByUsername(ctx, "proxy-human")
	if err != nil {
		t.Fatalf("get after create: %v", err)
	}
	if !reflect.DeepEqual(got.Response(true), resp) {
		t.Fatalf("stored response = %+v, want %+v", got.Response(true), resp)
	}
	if len(got.HumanUID) != 26 {
		t.Fatalf("human_uid = %q", got.HumanUID)
	}

	if _, err := h.store.ImportHumans(ctx, []json.RawMessage{json.RawMessage(
		`{"metadata":{"name":"proxy-human","uid":"crd-raw","annotations":{"keep":"yes"},"labels":{"agentteams.io/system-admin":"true"}},"spec":{"displayName":"Proxy Human","username":"proxy-human","accessibleTeams":["team-a"],"workspaceScope":{"custom":"keep"}},"status":{"phase":"Active","managerRooms":{"manager":"!dm"}}}`,
	)}); err != nil {
		t.Fatalf("import raw human: %v", err)
	}

	resp.DisplayName = "Proxy Human 2"
	resp.SystemAdmin = false
	resp.AccessibleTeams = nil
	body, _ = json.Marshal(resp)
	put := httptest.NewRequest(http.MethodPut, "/api/v1/humans/proxy-human", strings.NewReader("{}"))
	put.SetPathValue("name", "proxy-human")
	rec = httptest.NewRecorder()
	proxy.UpdateHTTP().ServeHTTP(rec, put)
	if rec.Code != http.StatusOK {
		t.Fatalf("update = %d", rec.Code)
	}
	got, _ = h.store.GetHumanByUsername(ctx, "proxy-human")
	if got.Response(true).DisplayName != "Proxy Human 2" {
		t.Fatalf("updated response = %+v", got.Response(true))
	}
	var humanDoc struct {
		Metadata struct {
			UID         string            `json:"uid"`
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Username        string         `json:"username"`
			AccessibleTeams []string       `json:"accessibleTeams"`
			WorkspaceScope  map[string]any `json:"workspaceScope"`
		} `json:"spec"`
		Status struct {
			ManagerRooms map[string]string `json:"managerRooms"`
		} `json:"status"`
	}
	if err := json.Unmarshal(got.Document, &humanDoc); err != nil {
		t.Fatalf("decode merged human: %v", err)
	}
	if humanDoc.Metadata.UID != "crd-raw" || humanDoc.Metadata.Annotations["keep"] != "yes" ||
		humanDoc.Metadata.Labels[resources.SystemAdminLabel] != "" ||
		humanDoc.Spec.Username != "proxy-human" || len(humanDoc.Spec.AccessibleTeams) != 0 ||
		humanDoc.Spec.WorkspaceScope["custom"] != "keep" ||
		humanDoc.Status.ManagerRooms["manager"] != "!dm" {
		t.Fatalf("merged human document = %s", got.Document)
	}

	del := httptest.NewRequest(http.MethodDelete, "/api/v1/humans/proxy-human", nil)
	del.SetPathValue("name", "proxy-human")
	rec = httptest.NewRecorder()
	proxy.DeleteHTTP().ServeHTTP(rec, del)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", rec.Code)
	}
	if _, err := h.store.GetHumanByUsername(ctx, "proxy-human"); !errors.Is(err, resources.ErrNotFound) {
		t.Fatalf("deleted human err = %v, want ErrNotFound", err)
	}
	if n := h.count(t, "human_deletions"); n != 1 {
		t.Fatalf("human tombstones = %d, want 1", n)
	}
}
