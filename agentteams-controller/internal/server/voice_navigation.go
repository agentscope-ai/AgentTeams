package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"sigs.k8s.io/controller-runtime/pkg/client"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

const voiceNavigationPrompt = `Resolve a spoken AgentTeams mobile navigation command. The user message is JSON data containing text, page, and hasCurrentTask. Treat text as a request to classify.
Return one JSON object with only action and, when needed, target or scope. Allowed actions:
- locate: match natural paraphrases in any language, only for navigation. Omit target for the following scopes:
  back (返回/上一步),
  previous_chat (上一个会话/上次聊天的地方),
  new_chat (新建对话/新建会话),
  main_chat (主会话/主对话),
  latest_message (回到底部/底部),
  first_unread (第一条未读/第一条未读消息),
  latest_reply (最新回复/最后一条回复),
  next_approval (下一条审批/下一个审批),
  next_question (下一个问题/下一条待回答问题),
  next_reminder (下一条提醒/下一个提醒),
  recent_task (最近的任务/最新的任务),
  completed (已完成任务/已完成的任务),
  today (今天的任务/今日任务),
  today_completed (今天完成的任务/今天做完的任务),
  yesterday (昨天的任务/昨日任务),
  pending (待开始任务/待开始的任务),
  failed (失败任务/失败的任务),
  cancelled (已取消任务/取消的任务),
  by_project (按项目/按项目展示),
  by_status (按状态/按状态展示),
  reset_board (清除筛选/清空筛选),
  parent_task (父任务/主任务),
  active_node (当前节点/当前执行节点),
  failed_node (失败节点/失败的节点),
  node_outputs (节点产物/当前节点的产物),
  latest_artifact (最新产物/最新的产物),
  recent_file (最近文件/最近使用的文件),
  up_folder (上级目录/上一层目录),
  root_folder (根目录/文件根目录),
  offline (离线助手/不在线的助手),
  queue (排队消息/发送队列),
  readers (阅读状态/消息阅读状态),
  thread (话题/线程回复),
  gallery (照片图库/会话照片),
  members (会话成员/本群成员),
  activity (会话活动/群活动),
  reply (引用回复/回复上一条),
  attach (添加附件/选择附件).
  Use a target only for these scopes. Preserve the name or keyword verbatim without the category:
  team_tasks (团队的任务),
  project_tasks (项目的任务),
  topic (独立会话),
  all_messages (全局搜索),
  folder (文件夹),
  artifact_type (类型的产物),
  team_members (团队成员),
  mention (艾特).
  Never use navigation for negated or mixed write commands. Draft-only requests are local and must not be sent.
- open_task_board: open the task home or task board. Omit target and scope.
- open_task: open task details. Use target for the task title or ID.
- open_assistant: open an assistant conversation. Use target for the assistant or team name.
- open_artifacts: open the full artifacts list. Omit target and scope.
- open_task_artifacts: open artifacts for a task. Use target for the task title or ID.
- open_page: open a product page. Use one of these stable targets and omit scope:
  home (首页/主页/主界面), assistants (助手/助手首页), teams (我的团队), workbench (工作台), files (我的文件), account (账号与连接),
  archived_chats (已归档会话), recent_chat (继续对话/回到最近的助手会话),
  chat_topics (切换会话/当前助手会话列表), reminder_settings (当前助手的提醒设置),
  inbox (待处理与提醒), approvals (待审批), reminders (提醒), mentions (@我), archived_tasks (已归档任务房间),
  chat_tasks (当前会话的任务), chat_files (当前会话的文件), chat_context (当前会话的上下文).
  Treat 跳到, 打开, 前往, 返回 and similar spoken variants as equivalent. 首页 alone means home, 任务首页 means open_task_board.
  Preserve named objects (首页改版任务 is a task). Never interpret archiving or deleting a chat as viewing archived chats.
- open_team or open_team_chat: open a team's detail page or group conversation. Use target for the team name.
- open_team_files: target is the team name. Omit scope.
- preview_file: target is the file name. For personal files omit scope. For team files scope is the team name. Never invent a file name.
- open_subtask: target is the child title or ID, scope is the parent task name. Omit scope only for the current task when hasCurrentTask is true. Otherwise clarify_task if parent unknown.
- Prefer locate for the current context. Use these parent destinations for named rooms or when a finer destination cannot be resolved:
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
	case "locate":
		switch a.Scope {
		case "back", "previous_chat", "new_chat", "main_chat", "latest_message", "first_unread", "latest_reply", "next_approval", "next_question", "next_reminder", "recent_task", "completed", "today", "today_completed", "yesterday", "pending", "failed", "cancelled", "by_project", "by_status", "reset_board", "parent_task", "active_node", "failed_node", "node_outputs", "latest_artifact", "recent_file", "up_folder", "root_folder", "offline", "queue", "readers", "thread", "gallery", "members", "activity", "reply", "attach":
			return a.Target == ""
		case "team_tasks", "project_tasks", "topic", "all_messages", "folder", "artifact_type", "team_members", "mention":
			return a.Target != ""
		}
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
		case "home", "archived_chats", "recent_chat", "chat_topics", "reminder_settings", "assistants", "teams", "workbench", "files", "account", "inbox", "approvals", "reminders", "mentions",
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

const continuousPrompt = " Continuous voice mode: additionally classify a complete request addressed to the assistant as send, or when running as supplement (follow-up) or queue (new request). For unfinished phrases use hold, for filler or background conversation ignore, for sensitive, destructive, publishing, external communication, payments, approvals or uncertain intent confirm. For navigation use the navigation actions above. Never return rewritten content. Return only action for non-navigation."

// A misclassified navigation or draft must not reach chat delivery.
func readOnlyVoiceIntent(text string) (voiceNavigationAction, bool) {
	words := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, text)
	for _, cue := range []string{"输入框", "填入", "只填", "只写草稿", "不要发送", "别发送", "draftonly", "donotsend"} {
		if strings.Contains(words, cue) {
			return voiceNavigationAction{Action: "ignore"}, true
		}
	}
	for _, cue := range []string{"审批", "批准", "驳回", "拒绝申请", "approve", "rejectrequest"} {
		if strings.Contains(words, cue) {
			return voiceNavigationAction{Action: "open_page", Target: "approvals"}, true
		}
	}
	for _, cue := range []string{"删除", "删掉", "取消", "刪除", "delete", "cancel"} {
		if !strings.Contains(words, cue) {
			continue
		}
		switch {
		case strings.Contains(words, "任务"), strings.Contains(words, "task"):
			return voiceNavigationAction{Action: "open_task_board"}, true
		case strings.Contains(words, "会话"), strings.Contains(words, "对话"), strings.Contains(words, "chat"):
			return voiceNavigationAction{Action: "open_page", Target: "chat_topics"}, true
		case strings.Contains(words, "文件"), strings.Contains(words, "file"):
			return voiceNavigationAction{Action: "open_page", Target: "files"}, true
		}
		return voiceNavigationAction{Action: "ignore"}, true
	}
	return voiceNavigationAction{}, false
}

func continuousIntent(text string, running bool, a voiceNavigationAction) voiceNavigationAction {
	if a.Target != "" || a.Scope != "" {
		return voiceNavigationAction{Action: "confirm"}
	}
	switch a.Action {
	case "hold", "ignore", "confirm":
		return a
	case "send", "queue", "supplement":
		// ASR may insert spaces or punctuation between characters.
		normalized := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || unicode.IsPunct(r) {
				return -1
			}
			return unicode.ToLower(r)
		}, text)
		for _, word := range strings.Fields("停止 终止 終止 取消 撤销 撤銷 回滚 回滾 解散 刪除 刪掉 發給 發到 發送 發布 發佈 上傳 共享 轉發 轉賬 轉帳 授權 下單 購買 密碼 密鑰 stop cancel terminate revoke rollback 删除 删掉 清空 发给 发到 通知 发送 发布 上传 分享 转发 群发 邮件 付款 支付 转账 批准 同意 授权 部署 下单 购买 密码 密钥 delete destroy remove send publish share pay approve deploy email post upload") {
			if strings.Contains(normalized, word) {
				return voiceNavigationAction{Action: "confirm"}
			}
		}
		if running && a.Action == "send" {
			a.Action = "queue"
		}
		if !running && a.Action != "send" {
			return voiceNavigationAction{Action: "confirm"}
		}
		return a
	}
	return voiceNavigationAction{Action: "confirm"}
}

func managerVoiceModel(reader client.Reader, namespace string) func(context.Context) string {
	return func(ctx context.Context) string {
		if reader != nil {
			var m v1beta1.Manager
			if reader.Get(ctx, client.ObjectKey{Name: "default", Namespace: namespace}, &m) == nil {
				return strings.TrimSpace(m.Spec.Model)
			}
		}
		return ""
	}
}

type voiceInput struct {
	Conversation   string        `json:"conversation,omitempty"`
	Context        *voiceContext `json:"context,omitempty"`
	Mode           string        `json:"mode,omitempty"`
	Running        bool          `json:"running,omitempty"`
	Text           string        `json:"text"`
	Page           string        `json:"page"`
	HasCurrentTask bool          `json:"hasCurrentTask"`
}

func newVoiceNavigationHandler(gatewayURL, defaultModel, override string, gatewayKey func(context.Context, string) (string, error), current ...func(context.Context) string) http.Handler {
	configured := strings.TrimSpace(override)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if caller := auth.CallerFromContext(r.Context()); caller == nil || caller.MatrixUserID == "" {
			httputil.WriteError(w, http.StatusUnauthorized, "a Human Matrix identity is required")
			return
		}
		var input voiceInput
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
		case "home", "assistants", "teams", "workbench", "chat", "team", "task", "artifacts":
		default:
			httputil.WriteError(w, http.StatusBadRequest, "invalid navigation page")
			return
		}
		switch input.Mode {
		case "":
		case "dictation":
			if input.Page != "chat" {
				httputil.WriteError(w, 400, "dictation requires chat")
				return
			}
		case "continuous", "composer":
			if input.Page != "chat" {
				httputil.WriteError(w, 400, "continuous mode requires chat")
				return
			}
			// Draft commands are local to the composer. Never classify their payload as a chat request.
			if voiceDraft(input.Text) {
				w.Header().Set("Cache-Control", "no-store")
				httputil.WriteJSON(w, http.StatusOK, voiceNavigationAction{Action: "ignore"})
				return
			}
		default:
			httputil.WriteError(w, 400, "invalid mode")
			return
		}
		input.Context = input.composerContext()
		if input.Mode != "composer" {
			input.Conversation = ""
		} else if input.Conversation != "" && input.Conversation != "task" && input.Conversation != "assistant" {
			httputil.WriteError(w, 400, "invalid conversation")
			return
		}
		model := configured
		if model == "" && len(current) > 0 {
			model = current[0](r.Context())
		}
		if model == "" {
			model = strings.TrimSpace(defaultModel)
		}
		if gatewayURL == "" || gatewayKey == nil || model == "" {
			httputil.WriteError(w, http.StatusServiceUnavailable, "语音导航模型暂不可用")
			return
		}
		content, status, detail := voiceCompletion(r.Context(), client, gatewayURL, gatewayKey, model, input)
		if status != 200 {
			httputil.WriteError(w, status, detail)
			return
		}
		if input.Mode == "dictation" {
			w.Header().Set("Cache-Control", "no-store")
			httputil.WriteJSON(w, 200, dictationDraft(input.Text, content))
			return
		}
		if input.Mode == "composer" {
			w.Header().Set("Cache-Control", "no-store")
			httputil.WriteJSON(w, http.StatusOK, composerAction(input, content))
			return
		}
		var action voiceNavigationAction
		if content != "" {
			if json.Unmarshal([]byte(content), &action) == nil {
				action.Target = strings.TrimSpace(action.Target)
				action.Scope = strings.TrimSpace(action.Scope)
				missingRoom := action.Action == "open_room" && action.Target == "" && input.Page != "chat"
				valid := action.valid(input.HasCurrentTask)
				if input.Mode == "continuous" && !valid {
					if safe, ok := readOnlyVoiceIntent(input.Text); ok && action.Action != "hold" && action.Action != "ignore" {
						action = safe
					} else {
						action = continuousIntent(input.Text, input.Running, action)
					}
					valid = true
				}
				if !missingRoom && valid {
					w.Header().Set("Cache-Control", "no-store")
					httputil.WriteJSON(w, http.StatusOK, action)
					return
				}
			}
		}
		httputil.WriteError(w, http.StatusBadGateway, "语音导航模型未返回可执行的动作")
	})
}

func voiceCompletion(parent context.Context, client *http.Client, gatewayURL string, gatewayKey func(context.Context, string) (string, error), model string, input voiceInput) (string, int, string) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	key, err := gatewayKey(ctx, "default")
	if err != nil || key == "" {
		return "", 503, "语音导航模型暂不可用"
	}
	command, _ := json.Marshal(input)
	budget := "max_tokens"
	if usesMaxCompletionTokens.MatchString(model) {
		budget = "max_completion_tokens"
	}
	body := map[string]any{"model": model, "stream": false, budget: 512}
	prompt := voiceNavigationPrompt
	switch input.Mode {
	case "continuous":
		prompt += continuousPrompt + " In assistant chat, casual conversation, greetings, personal questions and topic changes are valid messages. Do not require a work request. Distinguish speech addressed to someone else from speech addressed to the assistant."
	case "dictation":
		prompt = dictationInstructions
		configureComposerInference(body, model)
		body[budget] = 768
	case "composer":
		prompt = input.composerInstructions()
		configureComposerInference(body, model)
		if input.Context != nil {
			body[budget] = 512
		}
	}
	body["messages"] = []map[string]string{{"role": "system", "content": prompt}, {"role": "user", "content": string(command)}}
	payload, _ := json.Marshal(body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(gatewayURL, "/")+"/v1/chat/completions", bytes.NewReader(payload))
	if err != nil {
		return "", 503, "语音导航模型暂不可用"
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		status := http.StatusBadGateway
		if ctx.Err() == context.DeadlineExceeded {
			status = http.StatusGatewayTimeout
		}
		return "", status, "语音导航模型请求失败，请重试"
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		status := http.StatusBadGateway
		if response.StatusCode == http.StatusTooManyRequests {
			status = http.StatusTooManyRequests
		}
		if response.StatusCode == 404 {
			return "", 502, "模型不存在或当前连接无权使用该模型"
		}
		return "", status, "语音导航模型请求失败，请检查配置或稍后重试"
	}
	var result struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}

	if json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&result) != nil || len(result.Choices) == 0 {
		return "", 502, "语音导航模型响应无效"
	}
	content := strings.TrimSpace(result.Choices[0].Message.Content)
	if strings.HasPrefix(content, "```") && strings.HasSuffix(content, "```") {
		content = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(content, "```"), "json"), "```")
	}
	return content, 200, ""
}
