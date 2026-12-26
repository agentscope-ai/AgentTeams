package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestVoiceComposerDecision(t *testing.T) {
	for _, tc := range []struct {
		quality, intent, text string
		running               bool
		want                  string
	}{
		{"clear", "request", "标题放大一点", false, "send"},
		{"clear", "request", "标题放大一点", true, "supplement"},
		{"clear", "new_task", "另做一份提纲", true, "queue"},
		{"clear", "new_task", "做一份提纲", false, "send"},
		{"clear", "request", "把文件发给客户", false, "confirm"},
		{"uncertain", "request", "第三页", false, "confirm"},
		{"uncertain", "new_task", "做一份提纲", true, "confirm"},
		{"partial", "request", "把标题", false, "hold"},
		{"clear", "review", "对外发布", false, "confirm"},
		{"clear", "ignore", "我想想", false, "ignore"},
		{"clear", "draft", "先填上", false, "ignore"},
		{"clear", "navigate", "打开首页", true, "ignore"},
		{"clear", "unexpected", "再大一点", false, "confirm"},
		{"unknown", "request", "再大一点", false, "confirm"},
	} {
		raw := fmt.Sprintf(`{"quality":%q,"intent":%q}`, tc.quality, tc.intent)
		if got := composerAction(tc.text, tc.running, raw); got.Action != tc.want {
			t.Errorf("%+v got %+v", tc, got)
		}
	}
	for _, raw := range []string{"", "null", `{"action":"send"}`, `{"intent":"request"}`,
		`{"quality":"clear","intent":"request","text":"replacement"}`} {
		if got := composerAction("test", false, raw); got.Action != "confirm" {
			t.Errorf("unexpected decision for %q: %+v", raw, got)
		}
	}
}

func TestVoiceComposerHTTP(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Model    string
			Messages []struct{ Content string }
			Thinking struct{ Type string }
			Budget   int `json:"max_tokens"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "deepseek-v4.1-flash-1214" ||
			req.Thinking.Type != "disabled" || req.Budget != 96 || len(req.Messages) != 2 ||
			req.Messages[0].Content != composerPrompt || !strings.Contains(req.Messages[1].Content, "标题居中") {
			t.Error("unexpected composer inference request")
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, `{"quality":"clear","intent":"request"}`)
	}))
	defer upstream.Close()
	handler := newVoiceNavigationHandler(upstream.URL, "deepseek-v4.1-flash-1214", "",
		func(context.Context, string) (string, error) { return "test", nil })
	for _, tc := range []struct {
		text, page, action string
		code               int
	}{
		{"标题居中", "chat", "supplement", 200},
		{"填入：标题居中", "chat", "ignore", 200},
		{"标题居中", "home", "", 400},
	} {
		body := fmt.Sprintf(`{"text":%q,"page":%q,"mode":"composer","running":true}`, tc.text, tc.page)
		r := httptest.NewRequest("POST", "/api/v1/navigation/resolve", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{MatrixUserID: "@test:matrix.local"}))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var action voiceNavigationAction
		if w.Code != tc.code || json.Unmarshal(w.Body.Bytes(), &action) != nil || action.Action != tc.action {
			t.Errorf("unexpected response %d %s", w.Code, w.Body)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected number of model calls: %d", calls.Load())
	}
}

func TestVoiceComposerInferenceOptions(t *testing.T) {
	qwen := map[string]any{}
	configureComposerInference(qwen, "qwen3.5-flash")
	if qwen["enable_thinking"] != false || qwen["thinking"] != nil {
		t.Errorf("unexpected Qwen options: %v", qwen)
	}
	other := map[string]any{}
	configureComposerInference(other, "custom-model")
	if len(other) != 0 {
		t.Errorf("unexpected options for unknown model: %v", other)
	}
}
