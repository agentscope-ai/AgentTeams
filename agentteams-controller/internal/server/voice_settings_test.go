package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

type testVoiceBinding struct{}

func (testVoiceBinding) ValidateModelBinding(_ context.Context, provider, model string) error {
	if provider != "test" {
		return fmt.Errorf("wrong route")
	}
	return nil
}

func TestVoiceModelSwitch(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Model    string
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		if len(input.Messages) == 2 && input.Messages[0].Content == composerPrompt {
			if input.Model != "new" {
				t.Errorf("composer did not use the selected voice model: %s", input.Model)
			}
			fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, `{"quality":"clear","intent":"request"}`)
			return
		}
		if input.Model == "bad" {
			w.WriteHeader(404)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"action\":\"open_page\",\"target\":\"home\"}"}}]}`)
	}))
	defer upstream.Close()
	h := voiceSettings{resources: policyFixture(t), url: upstream.URL, key: func(context.Context, string) (string, error) { return "test", nil }, manager: func(context.Context) string { return "manager" }}
	h.resources.modelBindingValidator = testVoiceBinding{}
	request := func(method, role, body string, code int) map[string]string {
		req := withCaller(httptest.NewRequest(method, "/api/v1/navigation/model", strings.NewReader(body)), &auth.CallerIdentity{Role: role})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("want %d got %d %s", code, w.Code, w.Body.String())
		}
		var got map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	request("PUT", auth.RoleHuman, "{}", 403)
	save := func(provider, model, rev string, code int) map[string]string {
		return request("PUT", auth.RoleAdmin, fmt.Sprintf(`{"provider":%q,"model":%q,"revision":%q}`, provider, model, rev), code)
	}
	first := save("test", "new", "", 200)
	req := withCaller(httptest.NewRequest("POST", "/api/v1/navigation/resolve",
		strings.NewReader(`{"mode":"composer","text":"标题居中","page":"chat"}`)),
		&auth.CallerIdentity{Role: auth.RoleHuman, MatrixUserID: "@test:matrix.local"})
	w := httptest.NewRecorder()
	h.resolve(w, req)
	var action voiceNavigationAction
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &action) != nil || action.Action != "send" {
		t.Fatalf("composer resolve failed: %d %s", w.Code, w.Body)
	}
	rev := first["revision"]
	save("test", "bad", rev, 502)
	save("other", "new", rev, 400)
	save("test", "new", "", 409)
	if r := request("GET", auth.RoleAdmin, "", 200); r["effectiveModel"] != "new" || r["revision"] != rev {
		t.Fatal(r)
	}
	if r := save("", "", rev, 200); r["effectiveModel"] != "manager" {
		t.Fatal(r)
	}
}
