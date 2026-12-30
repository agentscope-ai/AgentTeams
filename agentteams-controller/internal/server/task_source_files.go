package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskblob"
)

type taskSourceFile struct {
	Event   string
	Name    string
	MXC     string
	RoomRef string `json:"room_ref,omitempty"`
}

// Only the configured homeserver receives the request. Never follow a URL
// supplied by a message, including redirects from the media endpoint.
var taskMediaURI = regexp.MustCompile(`^mxc://([a-zA-Z0-9][a-zA-Z0-9.-]*(?::[0-9]+)?)/([a-zA-Z0-9_-]+)$`)

// Keep uncommitted and assigned files outside the team-browsable output tree.
func sourceFilesPrefix(id, digest string) string {
	return "shared/tasks/" + id + "/source-input/" + digest + "/"
}

// Stage before registration. Concurrent requests with different selections
// cannot add files to the winning handoff, even after a partial upload.
func (h *TaskHandler) prepareSourceFiles(ctx context.Context, kind, actor, id string, files []taskSourceFile) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	policy, err := filePolicy(ctx, h.oss)
	if err != nil {
		return "", http.StatusServiceUnavailable
	}
	names := make(map[string]bool)
	for _, file := range files {
		if names[file.Name] {
			return "", http.StatusConflict
		}
		if !validTaskFileName(file.Name) || strings.Contains(file.Name, "/") || len(file.Name) > 255 ||
			strings.IndexFunc(file.Name, unicode.IsControl) >= 0 || file.RoomRef == "" && !taskMediaURI.MatchString(file.MXC) {
			return "", http.StatusBadRequest
		}
		names[file.Name] = true
	}
	selection, _ := json.Marshal(files)
	sum := sha256.Sum256(selection)
	digest := hex.EncodeToString(sum[:])
	prefix := sourceFilesPrefix(id, digest)
	for _, file := range files {
		if file.RoomRef != "" {
			if status := h.stageRoomInput(ctx, kind, actor, file.RoomRef, prefix+file.Name, policy.MaxBytes); status != 0 {
				return "", status
			}
			continue
		}
		parts := taskMediaURI.FindStringSubmatch(file.MXC)
		endpoint := "/_matrix/client/v1/media/download/" + url.PathEscape(parts[1]) + "/" + url.PathEscape(parts[2])
		response, err := h.coordination.taskMatrixGet(ctx, kind, actor, endpoint)
		if err != nil {
			return "", http.StatusServiceUnavailable
		}
		if status := h.storeSourceFile(ctx, prefix+file.Name, response, policy.MaxBytes); status != 0 {
			return "", status
		}
	}
	return digest, 0
}

func (h *TaskHandler) storeSourceFile(ctx context.Context, key string, response *http.Response, limit int64) int {
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return http.StatusServiceUnavailable
	}
	if response.ContentLength > limit {
		return http.StatusRequestEntityTooLarge
	}
	data, err := taskblob.Capture(response.Body, limit)
	if errors.Is(err, taskblob.ErrTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	if err != nil {
		return http.StatusServiceUnavailable
	}
	defer data.Close()
	if data.Size == 0 || (response.ContentLength > 0 && response.ContentLength != data.Size) || h.storeTaskBlob(ctx, key, data) != nil {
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
		RoomFile *struct {
			Ref  string `json:"ref"`
			Name string `json:"name"`
		} `json:"com.agentteams.room_file"`
		Relation json.RawMessage `json:"m.relates_to,omitempty"`
	} `json:"content"`
}

func (e taskTimelineEvent) hasFile() bool {
	return e.Content.Msgtype == "m.file" || e.Content.Msgtype == "m.text" && e.Content.RoomFile != nil
}

func (e taskTimelineEvent) sourceFile() taskSourceFile {
	if e.Content.Msgtype == "m.text" && e.Content.RoomFile != nil {
		item := e.Content.RoomFile
		if e.Room == "" || !strings.HasPrefix(item.Ref, roomScope(e.Room)+"/") {
			return taskSourceFile{Event: e.ID}
		}
		return taskSourceFile{Event: e.ID, Name: item.Name, RoomRef: item.Ref}
	}
	name := e.Content.Filename
	if name == "" {
		name = e.Content.Body
	}
	return taskSourceFile{Event: e.ID, Name: name, MXC: e.Content.URL}
}

type taskSourceCapture struct {
	files    []taskSourceFile
	event    string
	text     string
	relation json.RawMessage
}

// A reply is authoritative even if its target is outside the freshness page.
// Never infer a different attachment from quoted text or follow reply chains.
func (h *CoordinationHandler) referencedSourceFile(ctx context.Context, kind, actor, room, sender string, capture taskSourceCapture, older []taskTimelineEvent) (*taskSourceFile, int) {
	source := capture.event
	if len(capture.relation) == 0 {
		return namedSourceFile(room, sender, source, capture.text, older, "")
	}
	var relation struct {
		Reply struct {
			ID string `json:"event_id"`
		} `json:"m.in_reply_to"`
	}
	if json.Unmarshal(capture.relation, &relation) != nil || !strings.HasPrefix(relation.Reply.ID, "$") || relation.Reply.ID == source {
		return nil, 0
	}
	target, status := h.taskRoomEvent(ctx, kind, actor, room, relation.Reply.ID)
	if status == http.StatusForbidden {
		return nil, http.StatusConflict
	}
	if status != 0 {
		return nil, status
	}
	// Replying to a colleague or the assistant's text is not a file selection.
	if target.Type != "m.room.message" || !target.hasFile() {
		return nil, 0
	}
	if target.Sender != sender {
		return nil, http.StatusConflict
	}
	file := target.sourceFile()
	// Direct replies disambiguate multiple uploads with the same name.
	// A conflicting filename must be resolved before handing anything off.
	if _, status := namedSourceFile(room, sender, source, capture.text, older, file.Name); status != 0 {
		return nil, status
	}
	return &file, 0
}

// The page is newest first and filtered by sender. Stop at the first gap.
// Reject duplicate uploads and multiple matches instead of guessing.
func namedSourceFile(room, sender, source, text string, older []taskTimelineEvent, replyName string) (*taskSourceFile, int) {
	var lines []string
	for line := range strings.SplitSeq(text, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), ">") {
			lines = append(lines, line)
		}
	}
	text = strings.Join(lines, "\n")
	var match *taskSourceFile
	for _, event := range older {
		if event.Room != room || event.Sender != sender || event.Type != "m.room.message" ||
			!event.hasFile() || !strings.HasPrefix(event.ID, "$") || event.ID == source {
			break
		}
		file := event.sourceFile()
		if file.Name == "" || len(file.Name) > 255 || path.Ext(file.Name) == "" || !strings.Contains(text, file.Name) {
			continue
		}
		if replyName == file.Name {
			continue
		}
		if !mentionsSourceFilename(text, file.Name) {
			// No locale-specific verb lists. When the name touches another word,
			// ask for an exact selection rather than silently losing the input.
			if strings.Contains(quotedSourceTitle.ReplaceAllString(text, ""), file.Name) {
				return nil, http.StatusConflict
			}
			continue
		}
		if replyName != "" {
			return nil, http.StatusConflict
		}
		if match != nil {
			return nil, http.StatusConflict
		}
		match = &file
	}
	return match, 0
}

// A quoted title is a single unit. Do not interpret words inside it as
// instructions, even when the title itself begins with a verb.
var quotedSourceTitle = regexp.MustCompile(`《[^》]*》|「[^」]*」|『[^』]*』|“[^”]*”|‘[^’]*’|"[^"\n]*"|'[^'\n]*'|` + "`[^`\\n]*`")

func mentionsSourceFilename(text, name string) bool {
	// Require filename boundaries in every language. An arbitrary substring
	// could be a different upload (including paths, backups and title suffixes).
	const boundary = "[[:space:]()<>【】「」：，。！？、,:!?;；\\[\\]]"
	pattern := regexp.MustCompile("(^|" + boundary + ")" + regexp.QuoteMeta(name) + "($|" + boundary + "|\\.([[:space:]]|$))")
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
