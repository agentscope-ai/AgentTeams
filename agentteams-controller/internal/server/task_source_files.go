package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskblob"
)

type taskSourceFile struct {
	Name string
	MXC  string
}

// Only the configured homeserver receives the request. Never follow a URL
// supplied by a message, including redirects from the media endpoint.
var taskMediaURI = regexp.MustCompile(`^mxc://([a-zA-Z0-9][a-zA-Z0-9.-]*(?::[0-9]+)?)/([a-zA-Z0-9_-]+)$`)

func sourceFilesPrefix(root, digest string) string {
	return root + "/source-input/" + digest + "/"
}

// Stage before registration. Concurrent requests with different selections
// cannot add files to the winning handoff, even after a partial upload.
func (h *ProjectHandler) prepareSourceFiles(ctx context.Context, kind, actor, key string, files []taskSourceFile) (string, int) {
	policy, err := filePolicy()
	if err != nil {
		return "", http.StatusServiceUnavailable
	}
	names := make(map[string]bool)
	for _, file := range files {
		if !validTaskFileName(file.Name) || strings.Contains(file.Name, "/") || len(file.Name) > 255 ||
			strings.IndexFunc(file.Name, unicode.IsControl) >= 0 || names[file.Name] || !taskMediaURI.MatchString(file.MXC) {
			return "", http.StatusBadRequest
		}
		names[file.Name] = true
	}
	selection, _ := json.Marshal(files)
	sum := sha256.Sum256(selection)
	digest := hex.EncodeToString(sum[:])
	prefix := sourceFilesPrefix(path.Dir(key), digest)
	for _, file := range files {
		parts := taskMediaURI.FindStringSubmatch(file.MXC)
		endpoint := "/_matrix/client/v1/media/download/" + url.PathEscape(parts[1]) + "/" + url.PathEscape(parts[2])
		response, err := h.coordination.taskMatrixGet(ctx, kind, actor, endpoint)
		if err != nil {
			return "", http.StatusServiceUnavailable
		}
		if status := h.storeSourceFile(ctx, prefix+file.Name, response, min(policy.MaxBytes, taskblob.DefaultMaxBytes)); status != 0 {
			return "", status
		}
	}
	return digest, 0
}

func (h *ProjectHandler) storeSourceFile(ctx context.Context, key string, response *http.Response, limit int64) int {
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return http.StatusServiceUnavailable
	}
	if response.ContentLength > limit {
		return http.StatusRequestEntityTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || len(data) == 0 {
		return http.StatusServiceUnavailable
	}
	if int64(len(data)) > limit {
		return http.StatusRequestEntityTooLarge
	}
	err = h.oss.PutObjectIfAbsent(ctx, key, data)
	if errors.Is(err, oss.ErrPreconditionFailed) {
		previous, readErr := h.oss.GetObject(ctx, key)
		if readErr != nil || !bytes.Equal(previous, data) {
			return http.StatusConflict
		}
	} else if err != nil {
		return http.StatusServiceUnavailable
	}
	return 0
}

type taskTimelineEvent struct {
	ID      string `json:"event_id"`
	Room    string `json:"room_id"`
	Sender  string `json:"sender"`
	Type    string `json:"type"`
	Content struct {
		Body     string          `json:"body"`
		Answer   json.RawMessage `json:"com.agentteams.answer"`
		Msgtype  string          `json:"msgtype"`
		Filename string          `json:"filename"`
		URL      string          `json:"url"`
		Relation json.RawMessage `json:"m.relates_to,omitempty"`
	} `json:"content"`
}

func (e taskTimelineEvent) sourceFile() taskSourceFile {
	name := e.Content.Filename
	if name == "" {
		name = e.Content.Body
	}
	return taskSourceFile{name, e.Content.URL}
}

type taskSourceCapture struct {
	files    []taskSourceFile
	text     string
	relation json.RawMessage
}

// A reply is authoritative even if its target is outside the freshness page.
// Never infer a different attachment from quoted text or follow reply chains.
func (h *CoordinationHandler) referencedSourceFile(ctx context.Context, kind, actor, room, sender, source string, capture taskSourceCapture, older []taskTimelineEvent) (*taskSourceFile, int) {
	if len(capture.relation) == 0 {
		return namedSourceFile(room, sender, source, capture.text, older), 0
	}
	var relation struct {
		Reply struct {
			ID string `json:"event_id"`
		} `json:"m.in_reply_to"`
	}
	if json.Unmarshal(capture.relation, &relation) != nil || !strings.HasPrefix(relation.Reply.ID, "$") || relation.Reply.ID == source {
		return nil, 0
	}
	var target taskSourceCapture
	_, status := h.captureTaskSource(ctx, kind, actor, room, relation.Reply.ID, sender, &target)
	if status == http.StatusForbidden {
		return nil, 0
	}
	if status != 0 || len(target.files) == 0 {
		return nil, status
	}
	return &target.files[0], 0
}

// The page is newest first and filtered by sender. Stop at the first gap.
// Reject duplicate uploads and multiple matches instead of guessing.
func namedSourceFile(room, sender, source, text string, older []taskTimelineEvent) *taskSourceFile {
	var match *taskSourceFile
	for _, event := range older {
		if event.Room != room || event.Sender != sender || event.Type != "m.room.message" ||
			event.Content.Msgtype != "m.file" || !strings.HasPrefix(event.ID, "$") || event.ID == source {
			break
		}
		file := event.sourceFile()
		if file.Name == "" || len(file.Name) > 255 || path.Ext(file.Name) == "" || !strings.Contains(text, file.Name) {
			continue
		}
		if !mentionsSourceFilename(text, file.Name) {
			continue
		}
		if match != nil {
			return nil
		}
		match = &file
	}
	return match
}

// A quoted title is a single unit. Do not interpret words inside it as
// instructions, even when the title itself begins with a verb.
var quotedSourceTitle = regexp.MustCompile(`《[^》]*》|「[^」]*」|『[^』]*』|“[^”]*”|‘[^’]*’|"[^"\n]*"|'[^'\n]*'|` + "`[^`\\n]*`")

func mentionsSourceFilename(text, name string) bool {
	// Without separators, accept only a complete instruction prefix.
	// Treat other adjacent letters as part of a longer filename.
	const command = `(?:(?:请|麻烦)?(?:帮我)?(?:修改|优化|编辑|更新|美化|调整|处理|打开|查看|分析|总结|翻译|转换|使用|把|将))?`
	pattern := regexp.MustCompile(`(^|[^\p{L}\p{N}\p{M}_./-])` + command + regexp.QuoteMeta(name) + `($|[^a-zA-Z0-9_./-]|\.(\s|$))`)
	start := 0
	for _, span := range quotedSourceTitle.FindAllStringIndex(text, -1) {
		if pattern.MatchString(text[start:span[0]]) {
			return true
		}
		title := text[span[0]:span[1]]
		_, left := utf8.DecodeRuneInString(title)
		_, right := utf8.DecodeLastRuneInString(title)
		if title[left:len(title)-right] == name {
			return true
		}
		start = span[1]
	}
	return pattern.MatchString(text[start:])
}
