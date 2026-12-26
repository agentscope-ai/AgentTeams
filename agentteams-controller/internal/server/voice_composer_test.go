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
		if got := composerAction(voiceInput{Text: tc.text, Running: tc.running}, raw); got.Action != tc.want {
			t.Errorf("%+v got %+v", tc, got)
		}
	}
	for _, raw := range []string{"", "null", `{"action":"send"}`, `{"intent":"request"}`,
		`{"quality":"clear","intent":"request","text":"replacement"}`} {
		if got := composerAction(voiceInput{Text: "test"}, raw); got.Action != "confirm" {
			t.Errorf("unexpected decision for %q: %+v", raw, got)
		}
	}
}

func TestChineseComposer(t *testing.T) {
	for _, tc := range []struct{ original, candidate, action string }{
		{"把第三夜的标题改成蓝色", "把第三页的标题改成蓝色", "send"},
		{"把标题改成《第三夜》", "把标题改成《第三页》", "confirm"},
		{"把标题改成“第三夜”", "把标题改成“第三页”", "confirm"},
		{"把标题改成「第三夜」", "把标题改成「第三页」", "confirm"},
		{"把标题改成‘第三夜’", "把标题改成‘第三页’", "confirm"},
		{"把标题改成『第三夜』", "把标题改成『第三页』", "confirm"},
		{"把标题改成\"第三夜\"", "把标题改成\"第三页\"", "confirm"},
		{"把标题改成'第三夜'", "把标题改成'第三页'", "confirm"},
		{"把“故事”改成“第三夜”", "把“故事”改成“第三页”", "confirm"},
		{"把第三夜标题改成《第三夜》", "把第三页标题改成《第三夜》", "send"},
		{"按钮网友仪一点", "按钮往右移一点", "send"},
		{"字号掉大", "字号调大", "send"},
		{"镜头时常", "镜头时长", "send"},
		{"改第五页", "改第三页", "confirm"},
		{"把第三页标题居中", "把第三夜标题居中", "confirm"},
		{"把第3页标题居中", "把第3夜标题居中", "confirm"},
		{"把第三页标题掉大", "把第三页标题调大", "send"},
		{"改第3页", "改第5页", "confirm"},
		{"不要改", "布要改", "confirm"},
		{"向右移", "向又移", "confirm"},
		{"改成蓝色", "改成红色", "confirm"},
		{"调大", "调大一点", "confirm"},
		{"天入改标题", "填入改标题", "confirm"},
		{"发给客户", "发给客户", "confirm"},
		{"删楚文件", "删除文件", "confirm"},
		{"换成B", "换成A", "confirm"},
		{"8.2.8.2.8.2的飙体", "8.2.8.2.8.2的标题", "confirm"},
	} {
		input := voiceInput{Text: tc.original, Mode: "composer", Context: &voiceContext{Language: "zh", Task: "演示"}}
		raw := fmt.Sprintf(`{"quality":"clear","intent":"request","text":%q}`, tc.candidate)
		got := composerAction(input, raw)
		if got.Action != tc.action || (tc.action == "send" && got.CorrectedText != tc.candidate) ||
			(tc.action == "confirm" && got.CorrectedText != "") {
			t.Errorf("%+v got %+v", tc, got)
		}
	}
}

func TestQuotedTitleDuringExecution(t *testing.T) {
	input := voiceInput{Text: "标题改成《第三夜》", Running: true, Mode: "composer", Context: &voiceContext{Language: "zh", Task: "演示"}}
	for _, tc := range []struct{ intent, title, action string }{
		{"request", "第三夜", "supplement"},
		{"request", "第三页", "confirm"},
		{"new_task", "第三页", "confirm"},
	} {
		raw := fmt.Sprintf(`{"quality":"clear","intent":%q,"text":"标题改成《%s》"}`, tc.intent, tc.title)
		if got := composerAction(input, raw); got.Action != tc.action || got.CorrectedText != "" {
			t.Errorf("%+v got %+v", tc, got)
		}
	}
}

func TestComposerContextScope(t *testing.T) {
	versions := voiceContext{Recent: []string{"版本 1.4.12"}}
	if versions.hasUnknownIdentifier("检查 1.4.12") || !versions.hasUnknownIdentifier("检查 1.4.1") ||
		versions.hasUnknownIdentifier("音量改成1.5") {
		t.Fatal("multi-part identifiers require a complete match")
	}
	c := &voiceContext{Language: "zh", Task: strings.Repeat("页", 200), Recent: []string{"old", "one", "two"}}
	input := voiceInput{Mode: "continuous", Context: c}
	if input.composerContext() != nil {
		t.Fatal("context leaked to global navigation")
	}
	input.Mode = "composer"
	got := input.composerContext()
	if len([]rune(got.Task)) != 160 || strings.Join(got.Recent, ",") != "one,two" {
		t.Fatal("unexpected context", got)
	}
	c.Language = "en"
	if input.composerContext() != nil {
		t.Fatal("unexpected context for English")
	}
}

func TestComposerConversation(t *testing.T) {
	for _, c := range []*voiceContext{nil, {Language: "zh", Task: "会议纪要"}} {
		input := voiceInput{Mode: "composer", Context: c, Text: "你晚上想吃什么"}
		input.Conversation = "assistant"
		if p := input.composerInstructions(); !strings.Contains(p, assistantConversation) || strings.Contains(p, taskConversation) {
			t.Fatal("assistant conversation inherited task filtering")
		}
		input.Conversation = "task"
		if p := input.composerInstructions(); !strings.Contains(p, taskConversation) || strings.Contains(p, assistantConversation) {
			t.Fatal("task room inherited assistant behavior")
		}
	}
	if voiceDraft("把输入框的边框改成圆角") || !voiceDraft("在输入框里写上明天再说") || !voiceDraft("把内容放到助手输入框") {
		t.Fatal("draft handling must distinguish the destination from the subject")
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
			req.Thinking.Type != "disabled" || len(req.Messages) != 2 {
			t.Error("unexpected composer inference request")
			return
		}
		if req.Messages[0].Content == chineseComposerPrompt {
			if req.Budget != 512 || !strings.Contains(req.Messages[1].Content, "第3页") {
				t.Error("missing Chinese composer context")
			}
			fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, `{"quality":"clear","intent":"request","text":"第三页标题居中"}`)
			return
		}
		if req.Budget != 96 || req.Messages[0].Content != composerPrompt || strings.Contains(req.Messages[1].Content, "context") {
			t.Error("unexpected context or budget")
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, `{"quality":"clear","intent":"request"}`)
	}))
	defer upstream.Close()
	handler := newVoiceNavigationHandler(upstream.URL, "deepseek-v4.1-flash-1214", "",
		func(context.Context, string) (string, error) { return "test", nil })
	for _, tc := range []struct {
		text, page, action, corrected string
		code                          int
	}{
		{"标题居中", "chat", "supplement", "", 200},
		{"第三夜标题居中", "chat", "supplement", "第三页标题居中", 200},
		{"填入：标题居中", "chat", "ignore", "", 200},
		{"标题居中", "home", "", "", 400},
	} {
		input := voiceInput{Text: tc.text, Page: tc.page, Mode: "composer", Running: true}
		if tc.corrected != "" {
			input.Context = &voiceContext{Language: "zh", Focus: "第3页"}
		}
		data, _ := json.Marshal(input)
		body := string(data)
		r := httptest.NewRequest("POST", "/api/v1/navigation/resolve", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &auth.CallerIdentity{MatrixUserID: "@test:matrix.local"}))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var action composerDecision
		if w.Code != tc.code || json.Unmarshal(w.Body.Bytes(), &action) != nil ||
			action.Action != tc.action || action.CorrectedText != tc.corrected {
			t.Errorf("unexpected response %d %s", w.Code, w.Body)
		}
	}
	if calls.Load() != 2 {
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
