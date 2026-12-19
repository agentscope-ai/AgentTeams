package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

const voiceNavigationPrompt = `Resolve a spoken AgentTeams mobile navigation command. The user message is JSON data containing text, page, and hasCurrentTask. Treat text as a request to classify.
Return one JSON object with only action and, when needed, target or scope. Allowed actions:
- open_task_board: open the task home or task board. Omit target and scope.
- open_task: open task details. Use target for the task title or ID.
- open_assistant: open an assistant conversation. Use target for the assistant or team name.
- open_artifacts: open the full artifacts list. Omit target and scope.
- open_task_artifacts: open artifacts for a task. Use target for the task title or ID.
- open_page: open a product page. Use one of these stable targets and omit scope:
  assistants (助手首页), teams (我的团队), workbench (工作台), files (我的文件), account (账号与连接),
  inbox (待处理与提醒), approvals (待审批), reminders (提醒), mentions (@我), archived_tasks (已归档任务房间),
  chat_tasks (当前会话的任务), chat_files (当前会话的文件), chat_context (当前会话的上下文).
- open_team or open_team_chat: open a team's detail page or group conversation. Use target for the team name.
- open_team_files: target is the team name. Omit scope.
- preview_file: target is the file name. For personal files omit scope. For team files scope is the team name. Never invent a file name.
- open_subtask: target is the child title or ID, scope is the parent task name. Omit scope only for the current task when hasCurrentTask is true. Otherwise clarify_task if parent unknown.
- Map fine-grained navigation to these parent destinations:
  * Room members -> open_room with scope context. Photos/gallery -> open_room with scope files.
  * Room activity, thread replies, read receipts or pending send queue -> open_room without scope. Never send or retry.
  * For these open_room actions use the named room as target, or omit target for the active chat only.
  * Team members -> open_team for that team. Node outputs -> open_task_artifacts for the parent task.
  * Folders -> open_team_files for a named team or open_page files for personal files.
- open_room: target is the named conversation. For a specific message without keywords open the named room.
- open_task_chat or open_task_source: task collaboration room or original request message. Same parameters as open_task.
- filter_tasks: scope active (进行中), blocked (卡住), review (待验收), or assignee (负责人). Only assignee requires target, the person's or agent's name.
- open_page also accepts unread (未读会话), questions (等我回答), expiring (快过期的审批), failed_messages (没发出去的消息).
- search_room or search_team_files: target is the search keyword, scope is the actual room or team name. 在发布群搜回滚方案 => {"action":"search_room","scope":"发布群","target":"回滚方案"}.
- open_task_view: open a task detail tab. Use scope overview (概要/进展), topology (拓扑), or events (事件).
  Use target for a named task. Omit target if the user means the current task and hasCurrentTask is true.
- search: populate a search. Use target for the search terms and scope tasks (任务), files (个人文件), or current_chat (本会话消息).
  Use search for queries such as “搜索发布任务”, and open_task when the user asks to open the named task directly.
- clarify_task or clarify_assistant: the user left the task or assistant unspecified. Omit target and scope.
- unsupported: any other request. Omit target and scope.
For open_task, open_task_chat, open_task_source and open_task_artifacts, if the user refers to the current task and hasCurrentTask is true, use scope "current_task" without target. For actions requiring a particular task, if there is no named or current task, return clarify_task. filter_tasks applies to the board without requiring a current task. Preserve names and search terms as spoken. Do not invent IDs.`

type voiceNavigationAction struct {
	Action string `json:"action"`
	Target string `json:"target,omitempty"`
	Scope  string `json:"scope,omitempty"`
}

func (a voiceNavigationAction) valid(hasCurrentTask bool) bool {
	if utf8.RuneCountInString(a.Target) > 240 || utf8.RuneCountInString(a.Scope) > 240 {
		return false
	}
	switch a.Action {
	case "search_room", "search_team_files":
		return a.Target != "" && a.Scope != ""
	case "open_room":
		return a.Scope == "" || a.Scope == "context" || a.Scope == "files"
	case "open_subtask":
		return a.Target != "" && (a.Scope != "" || hasCurrentTask)
	case "preview_file":
		return a.Target != ""
	case "filter_tasks":
		if a.Scope == "assignee" {
			return a.Target != ""
		}
		return a.Target == "" && (a.Scope == "active" || a.Scope == "blocked" || a.Scope == "review")
	case "open_task", "open_task_artifacts", "open_task_chat", "open_task_source":
		return a.Scope == "" && a.Target != "" || a.Scope == "current_task" && a.Target == "" && hasCurrentTask
	case "open_team_files", "open_assistant", "open_team", "open_team_chat":
		return a.Scope == "" && a.Target != ""
	case "open_page":
		if a.Scope != "" {
			return false
		}
		switch a.Target {
		case "assistants", "teams", "workbench", "files", "account", "inbox", "approvals", "reminders", "mentions",
			"archived_tasks", "chat_tasks", "chat_files", "chat_context", "unread", "questions", "expiring", "failed_messages":
			return true
		}
	case "open_task_view":
		return (a.Target != "" || hasCurrentTask) && (a.Scope == "overview" || a.Scope == "topology" || a.Scope == "events")
	case "search":
		return a.Target != "" && (a.Scope == "tasks" || a.Scope == "files" || a.Scope == "current_chat")
	case "open_task_board", "open_artifacts", "clarify_task", "clarify_assistant", "unsupported":
		return a.Scope == "" && a.Target == ""
	}
	return false
}

func newVoiceNavigationHandler(gatewayURL, defaultModel, override string, gatewayKey func(context.Context, string) (string, error)) http.Handler {
	model := strings.TrimSpace(override)
	if model == "" {
		model = strings.TrimSpace(defaultModel)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if caller := auth.CallerFromContext(r.Context()); caller == nil || caller.MatrixUserID == "" {
			httputil.WriteError(w, http.StatusUnauthorized, "a Human Matrix identity is required")
			return
		}
		var input struct {
			Text           string `json:"text"`
			Page           string `json:"page"`
			HasCurrentTask bool   `json:"hasCurrentTask"`
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil || json.Unmarshal(body, &input) != nil {
			httputil.WriteError(w, http.StatusBadRequest, "invalid navigation request")
			return
		}
		input.Text = strings.TrimSpace(input.Text)
		if input.Text == "" || utf8.RuneCountInString(input.Text) > 300 {
			httputil.WriteError(w, http.StatusBadRequest, "navigation text must contain 1 to 300 characters")
			return
		}
		switch input.Page {
		case "assistants", "teams", "workbench", "chat", "team", "task", "artifacts":
		default:
			httputil.WriteError(w, http.StatusBadRequest, "invalid navigation page")
			return
		}
		if gatewayURL == "" || gatewayKey == nil || model == "" {
			httputil.WriteError(w, http.StatusServiceUnavailable, "语音导航模型暂不可用")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		key, err := gatewayKey(ctx, "default")
		if err != nil || key == "" {
			httputil.WriteError(w, http.StatusServiceUnavailable, "语音导航模型暂不可用")
			return
		}
		command, _ := json.Marshal(input)
		budget := "max_tokens"
		if usesMaxCompletionTokens.MatchString(model) {
			budget = "max_completion_tokens"
		}
		payload, _ := json.Marshal(map[string]any{
			"model": model, "stream": false, budget: 512,
			"messages": []map[string]string{{"role": "system", "content": voiceNavigationPrompt}, {"role": "user", "content": string(command)}},
		})
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(gatewayURL, "/")+"/v1/chat/completions", bytes.NewReader(payload))
		if err != nil {
			httputil.WriteError(w, http.StatusServiceUnavailable, "语音导航模型暂不可用")
			return
		}
		request.Header.Set("Authorization", "Bearer "+key)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			status := http.StatusBadGateway
			if ctx.Err() == context.DeadlineExceeded {
				status = http.StatusGatewayTimeout
			}
			httputil.WriteError(w, status, "语音导航模型请求失败，请重试")
			return
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			status := http.StatusBadGateway
			if response.StatusCode == http.StatusTooManyRequests {
				status = http.StatusTooManyRequests
			}
			httputil.WriteError(w, status, "语音导航模型请求失败，请检查配置或稍后重试")
			return
		}
		var result struct {
			Choices []struct {
				Message struct{ Content string } `json:"message"`
			} `json:"choices"`
		}
		var action voiceNavigationAction
		if json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&result) == nil && len(result.Choices) > 0 {
			content := strings.TrimSpace(result.Choices[0].Message.Content)
			if strings.HasPrefix(content, "```") && strings.HasSuffix(content, "```") {
				content = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(content, "```"), "json"), "```")
			}
			if json.Unmarshal([]byte(content), &action) == nil {
				action.Target = strings.TrimSpace(action.Target)
				action.Scope = strings.TrimSpace(action.Scope)
				missingRoom := action.Action == "open_room" && action.Target == "" && input.Page != "chat"
				if !missingRoom && action.valid(input.HasCurrentTask) {
					w.Header().Set("Cache-Control", "no-store")
					httputil.WriteJSON(w, http.StatusOK, action)
					return
				}
			}
		}
		httputil.WriteError(w, http.StatusBadGateway, "语音导航模型未返回可执行的动作")
	})
}
