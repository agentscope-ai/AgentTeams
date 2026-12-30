package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskblob"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var roomFileID = regexp.MustCompile("^[a-f0-9]{32}$")

func roomScope(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

// A reference is never a credential. Ask the local server about the actual
// bearer on every operation, including after a leave or a kick.
func matrixFileQuery(r *http.Request, server, endpoint string, out any) error {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(server, "/")+"/_matrix/client/v3/"+endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", r.Header.Get("Authorization"))
	c := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New("matrix authorization unavailable")
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out)
}

func (h *TaskHandler) roomFiles(server string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			writeError(w, 401, "需要登录 Matrix")
			return
		}
		var joined struct {
			Rooms []string `json:"joined_rooms"`
		}
		if matrixFileQuery(r, server, "joined_rooms", &joined) != nil {
			writeError(w, 403, "无法验证会话成员身份")
			return
		}
		room := ""
		for _, id := range joined.Rooms {
			if (r.Method == "POST" && id == r.URL.Query().Get("room")) || (r.Method == "GET" && roomScope(id) == r.PathValue("scope")) {
				room = id
				break
			}
		}
		if room == "" {
			writeError(w, 403, "仅当前会话成员可以访问附件")
			return
		}
		store, ok := h.oss.(oss.RangeReader)
		if !ok {
			writeError(w, 503, "会话存储不可用")
			return
		}
		scope := roomScope(room)
		prefix := "control/room-files/" + scope + "/"
		ctx := r.Context()
		if r.Method == "GET" {
			id := r.PathValue("id")
			if !roomFileID.MatchString(id) {
				writeError(w, 404, "附件不存在")
				return
			}
			key := prefix + id
			meta, err := h.oss.StatMeta(ctx, key)
			if err != nil {
				writeError(w, 404, "附件不存在")
				return
			}
			stream, err := store.OpenRange(ctx, key, 0, meta.Size, meta.ETag)
			if err != nil {
				writeError(w, 503, "无法读取附件")
				return
			}
			defer stream.Close()
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", "attachment")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
			io.CopyN(w, stream, meta.Size)
			return
		}
		policy, err := filePolicy(ctx, h.oss)
		if err != nil {
			writeError(w, 503, "读取文件限制失败")
			return
		}
		tooLarge := func() {
			writeError(w, 413, "附件超过会话文件上限 "+strconv.FormatInt(policy.MaxBytes, 10)+" 字节")
		}
		if r.ContentLength > policy.MaxBytes {
			tooLarge()
			return
		}
		var src io.Reader = r.Body
		size := r.ContentLength
		if r.URL.Query().Get("copy") == "1" {
			var source struct {
				Human, Path, ETag string
				Size              int64
			}
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&source) != nil || source.Human == "" {
				writeError(w, 400, "个人文件参数无效")
				return
			}
			path, err := validateHumanFilePath(source.Path)
			if err != nil || path == "" {
				writeError(w, 400, "文件路径无效")
				return
			}
			var who struct {
				User string `json:"user_id"`
			}
			var human v1.Human
			if matrixFileQuery(r, server, "account/whoami", &who) != nil || who.User == "" || h.client == nil || h.client.Get(ctx, client.ObjectKey{Namespace: h.namespace, Name: source.Human}, &human) != nil || human.Status.MatrixUserID != who.User {
				writeError(w, 403, "只能发送自己的文件")
				return
			}
			key := humanFilesPrefix(human.Spec.EffectiveUsername(human.Name)) + path
			meta, err := h.oss.StatMeta(ctx, key)
			if err != nil || isHumanFileTombstone(meta) {
				writeError(w, 404, "个人文件不存在")
				return
			}
			if meta.Size > policy.MaxBytes {
				tooLarge()
				return
			}
			if meta.Size != source.Size || (source.ETag != "" && strings.Trim(source.ETag, "\"") != strings.Trim(meta.ETag, "\"")) {
				writeError(w, 409, "文件已更新，请重新选择")
				return
			}
			stream, err := store.OpenRange(ctx, key, 0, meta.Size, meta.ETag)
			if err != nil {
				writeError(w, 503, "无法复制个人文件")
				return
			}
			defer stream.Close()
			src = stream
			size = meta.Size
		}
		data, err := taskblob.Capture(src, policy.MaxBytes)
		if errors.Is(err, taskblob.ErrTooLarge) {
			tooLarge()
			return
		}
		if err != nil {
			writeError(w, 502, "附件传输失败")
			return
		}
		defer data.Close()
		if data.Size == 0 || size >= 0 && data.Size != size {
			writeError(w, 400, "附件为空或传输不完整")
			return
		}
		var nonce [16]byte
		if _, err = rand.Read(nonce[:]); err != nil {
			writeError(w, 500, "创建附件失败")
			return
		}
		id := hex.EncodeToString(nonce[:])
		if h.storeTaskBlob(ctx, prefix+id, data) != nil {
			writeError(w, 503, "会话附件保存失败")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ref": scope + "/" + id, "size": data.Size})
	}
}

// Recheck the receiving agent's live membership before copying a verified
// requester's attachment into the existing read-only task input pipeline.
func (h *TaskHandler) stageRoomInput(ctx context.Context, kind, actor, ref, key string, limit int64) int {
	scope, id, ok := strings.Cut(ref, "/")
	if !ok || !roomFileID.MatchString(id) {
		return 400
	}
	res, err := h.coordination.taskMatrixGet(ctx, kind, actor, "/_matrix/client/v3/joined_rooms")
	if err != nil {
		return 503
	}
	defer res.Body.Close()
	var joined struct {
		Rooms []string `json:"joined_rooms"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&joined) != nil {
		return 403
	}
	for _, room := range joined.Rooms {
		if roomScope(room) != scope {
			continue
		}
		reader, ok := h.oss.(oss.RangeReader)
		if !ok {
			return 503
		}
		source := "control/room-files/" + ref
		meta, err := h.oss.StatMeta(ctx, source)
		if err != nil {
			return 404
		}
		if meta.Size > limit {
			return 413
		}
		stream, err := reader.OpenRange(ctx, source, 0, meta.Size, meta.ETag)
		if err != nil {
			return 503
		}
		return h.storeSourceFile(ctx, key, &http.Response{Body: stream, StatusCode: 200, ContentLength: meta.Size}, limit)
	}
	return 403
}
