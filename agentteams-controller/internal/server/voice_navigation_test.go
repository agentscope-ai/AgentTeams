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

func TestVoiceNavigation(t *testing.T) {
	for _, tc := range []struct {
		name, override, model, result string
		status                        int
	}{
		{"default", "", "default-model", `{"action":"open_task_artifacts","scope":"current_task"}`, 200},
		{"task board", "", "default-model", `{"action":"open_task_board"}`, 200},
		{"inbox", "", "default-model", `{"action":"open_page","target":"inbox"}`, 200},
		{"team chat", "", "default-model", `{"action":"open_team_chat","target":"End Team"}`, 200},
		{"current task events", "", "default-model", `{"action":"open_task_view","scope":"events"}`, 200},
		{"task search", "", "default-model", `{"action":"search","target":"发布","scope":"tasks"}`, 200},
		{"team files", "", "default-model", `{"action":"open_team_files","target":"设计"}`, 200},
		{"subtask", "", "default-model", `{"action":"open_subtask","target":"验收","scope":"发布"}`, 200},
		{"preview", "", "default-model", `{"action":"preview_file","target":"周报.pdf"}`, 200},
		{"missing filename", "", "default-model", `{"action":"preview_file","scope":"设计"}`, 502},
		{"members", "", "default-model", `{"action":"open_room","target":"发布群","scope":"context"}`, 200},
		{"gallery", "", "default-model", `{"action":"open_room","target":"发布群","scope":"files"}`, 200},
		{"missing room", "", "default-model", `{"action":"open_room"}`, 502},
		{"room search", "", "default-model", `{"action":"search_room","target":"上线","scope":"发布群"}`, 200},
		{"missing team", "", "default-model", `{"action":"search_team_files","target":"报告"}`, 502},
		{"missing owner", "", "default-model", `{"action":"filter_tasks","scope":"assignee"}`, 502},
		{"blocked", "", "default-model", `{"action":"filter_tasks","scope":"blocked"}`, 200},
		{"task source", "", "default-model", `{"action":"open_task_source","scope":"current_task"}`, 200},
		{"unregistered page", "", "default-model", `{"action":"open_page","target":"other"}`, 502},
		{"missing search term", "", "default-model", `{"action":"search","scope":"files"}`, 502},
		{"override", "navigation-model", "navigation-model", `{"action":"open_assistant","target":"End Team"}`, 200},
		{"unsupported action", "", "default-model", `{"action":"send_message","target":"Hi"}`, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer gateway-test-key" {
					t.Errorf("unexpected upstream request: %s", r.URL.Path)
				}
				var body struct {
					Model    string                           `json:"model"`
					Messages []struct{ Role, Content string } `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != tc.model || len(body.Messages) != 2 || !strings.Contains(body.Messages[1].Content, `"hasCurrentTask":true`) {
					t.Errorf("unexpected model request: %+v (%v)", body, err)
				}
				fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, tc.result)
			}))
			defer upstream.Close()
			h := newVoiceNavigationHandler(upstream.URL, "default-model", tc.override, func(context.Context, string) (string, error) { return "gateway-test-key", nil })
			r := httptest.NewRequest(http.MethodPost, "/api/v1/navigation/resolve", strings.NewReader(`{"text":"看看任务产物","page":"task","hasCurrentTask":true}`))
			r = r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{MatrixUserID: "@test:matrix.local"}))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || (tc.status == 200 && strings.TrimSpace(w.Body.String()) != tc.result) {
				t.Fatalf("status %d, response %s", w.Code, w.Body)
			}
		})
	}
}
