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

func TestReadOnlyVoiceIntent(t *testing.T) {
	for words, expected := range map[string]voiceNavigationAction{
		"删，除这个会话":   {Action: "open_page", Target: "chat_topics"},
		"取消任务":      {Action: "open_task_board"},
		"审批通过":      {Action: "open_page", Target: "approvals"},
		"输入框填入取消任务": {Action: "ignore"},
	} {
		if got, ok := readOnlyVoiceIntent(words); !ok || got != expected {
			t.Errorf("%s: got %+v", words, got)
		}
	}
	if _, ok := readOnlyVoiceIntent("帮我查天气"); ok {
		t.Fatal("ordinary chat intercepted")
	}
}

func TestVoiceNavigation(t *testing.T) {
	for _, tc := range []struct {
		name, override, model, result string
		status                        int
	}{
		{"default", "", "default-model", `{"action":"open_task_artifacts","scope":"current_task"}`, 200},
		{"home", "", "default-model", `{"action":"open_page","target":"home"}`, 200},
		{"shortcut", "", "default-model", `{"action":"locate","scope":"by_project"}`, 200},
		{"named", "", "default-model", `{"action":"locate","target":"研发","scope":"team_tasks"}`, 200},
		{"missing team name", "", "default-model", `{"action":"locate","scope":"team_tasks"}`, 502},
		{"unsafe", "", "default-model", `{"action":"locate","scope":"delete"}`, 502},
		{"recent_chat", "", "default-model", `{"action":"open_page","target":"recent_chat"}`, 200},
		{"archived_chats", "", "default-model", `{"action":"open_page","target":"archived_chats"}`, 200},
		{"chat_topics", "", "default-model", `{"action":"open_page","target":"chat_topics"}`, 200},
		{"reminder_settings", "", "default-model", `{"action":"open_page","target":"reminder_settings"}`, 200},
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
			page := "task"
			if tc.name == "recent_chat" {
				page = "home"
			}
			r := httptest.NewRequest(http.MethodPost, "/api/v1/navigation/resolve", strings.NewReader(fmt.Sprintf(`{"text":"看看任务产物","page":%q,"hasCurrentTask":true}`, page)))
			r = r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{MatrixUserID: "@test:matrix.local"}))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || (tc.status == 200 && strings.TrimSpace(w.Body.String()) != tc.result) {
				t.Fatalf("status %d, response %s", w.Code, w.Body)
			}
		})
	}
}

func TestVoiceNavigationContinuous(t *testing.T) {
	for _, tt := range []struct {
		text, action, want string
		running            bool
	}{
		{"停 止当前执行", "send", "confirm", false},
		{"終止執行", "supplement", "confirm", true},
		{"發給同事", "queue", "confirm", true},
		{"请删，除所有文件", "send", "confirm", false},
		{"Cancel this job", "send", "confirm", false},
		{"停止", "hold", "hold", true},
		{"帮我查天气", "send", "send", false}, {"再加一项", "supplement", "supplement", true}, {"新问题", "send", "queue", true}, {"删除文件", "send", "confirm", false}, {"发给同事", "supplement", "confirm", true}, {"嗯", "ignore", "ignore", false}, {"我想", "hold", "hold", false}, {"未知", "malformed", "confirm", false},
	} {
		a := voiceNavigationAction{Action: tt.action}
		if a.valid(false) || continuousIntent(tt.text, tt.running, a).Action != tt.want {
			t.Errorf("unexpected result for %+v", tt)
		}
	}
}

func TestVoiceNavigationDraftNeverDispatches(t *testing.T) {
	handler := newVoiceNavigationHandler("http://example.invalid", "default", "",
		func(context.Context, string) (string, error) {
			t.Fatal("draft must not reach the model")
			return "", nil
		})
	for _, text := range []string{"填 入：打开首页", "在输，入框写上停止当前执行", "只写草稿，不要发送"} {
		body := fmt.Sprintf(`{"text":%q,"page":"chat","mode":"continuous","running":true}`, text)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/navigation/resolve", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{MatrixUserID: "@test:matrix.local"}))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		var action voiceNavigationAction
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &action) != nil || action.Action != "ignore" {
			t.Fatalf("unexpected response %d %s", w.Code, w.Body)
		}
	}
}

func TestVoiceNavigationContinuousHTTP(t *testing.T) {
	for _, tc := range []struct {
		text, suggestion, expected string
		running                    bool
	}{
		{"帮我查天气", "send", "send", false},
		{"再加一项", "supplement", "supplement", true},
		{"另一个问题", "send", "queue", true},
		{"请把文件发给同事", "send", "confirm", false},
		{"还没想清楚", "unknown", "confirm", true},
		{"我想", "hold", "hold", false},
		{"嗯", "ignore", "ignore", false},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Model    string
					Messages []struct{ Content string }
				}
				var command struct {
					Text, Mode string
					Running    bool
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "current-manager" ||
					len(req.Messages) != 2 || !strings.Contains(req.Messages[0].Content, continuousPrompt) ||
					json.Unmarshal([]byte(req.Messages[1].Content), &command) != nil ||
					command.Running != tc.running || command.Mode != "continuous" || command.Text != tc.text {
					t.Error("wrong continuous navigation request or model")
				}
				fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, fmt.Sprintf(`{"action":%q}`, tc.suggestion))
			}))
			defer upstream.Close()
			handler := newVoiceNavigationHandler(upstream.URL, "fallback", "",
				func(context.Context, string) (string, error) { return "test", nil },
				func(context.Context) string { return "current-manager" })
			body := fmt.Sprintf(`{"text":%q,"page":"chat","mode":"continuous","running":%t}`, tc.text, tc.running)
			r := httptest.NewRequest(http.MethodPost, "/api/v1/navigation/resolve", strings.NewReader(body))
			r = r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{MatrixUserID: "@test:matrix.local"}))
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			var action voiceNavigationAction
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &action) != nil || action.Action != tc.expected {
				t.Fatalf("unexpected response %d %s", w.Code, w.Body)
			}
		})
	}
}
