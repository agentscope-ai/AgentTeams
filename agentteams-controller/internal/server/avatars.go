package server

import (
	"bytes"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

//go:embed avatarassets
var avatarAssets embed.FS

type avatarHandler struct{ dir, matrix string }

func (h avatarHandler) updateAgent(deps ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := auth.CallerFromContext(r.Context())
		if user == nil || user.Role != auth.RoleAdmin {
			httputil.WriteError(w, 403, "admin required")
			return
		}
		name := r.PathValue("name")
		r.SetPathValue("kind", "agent")
		var worker v1.Worker
		if err := depsServiceFirstReader(deps).Get(r.Context(), client.ObjectKey{Namespace: deps.Namespace, Name: name}, &worker); err != nil {
			writeK8sError(w, "get worker", err)
			return
		}
		h.serve(w, r, user)
	}
}

func avatarDefault(kind, name string) string {
	if kind == "agent" && name == "default" {
		return "agentteams"
	}
	series, n := "open-peeps", uint32(6)
	if kind == "agent" {
		series, n = "animal", 16
	}
	hash := uint32(2166136261)
	for _, c := range name {
		hash = (hash ^ uint32(c)) * 16777619
	}
	return fmt.Sprintf("%s-%d", series, hash%n+1)
}

var avatarPoses = map[[32]byte]string{}

var avatarIDs = func() map[string]string {
	ids := map[string]string{"agentteams": "agent"}
	for _, kind := range []string{"human", "agent"} {
		data, err := avatarAssets.ReadFile("avatarassets/" + kind + ".json")
		var catalog struct{ Presets []struct{ ID string } }
		if err != nil || json.Unmarshal(data, &catalog) != nil {
			panic("invalid avatar catalog")
		}
		for _, p := range catalog.Presets {
			ids[p.ID] = kind
		}
	}
	for id, kind := range ids {
		if kind == "agent" {
			src, _ := avatarAssets.ReadFile("avatarassets/" + id + ".png")
			avatarPoses[sha256.Sum256(src)] = id
		}
	}
	return ids
}()

func (h avatarHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user := auth.CallerFromContext(r.Context())
	if user == nil || (user.Role != auth.RoleAdmin && (user.MatrixUserID == "" || user.Username == "")) {
		httputil.WriteError(w, 401, "human login required")
		return
	}
	h.serve(w, r, user)
}

func (h avatarHandler) serve(w http.ResponseWriter, r *http.Request, user *auth.CallerIdentity) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	kind, name := r.PathValue("kind"), r.PathValue("name")
	if kind == "" {
		kind = r.URL.Query().Get("kind")
		if kind != "human" && kind != "agent" {
			http.NotFound(w, r)
			return
		}
		data, _ := avatarAssets.ReadFile("avatarassets/" + kind + ".json")
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
		return
	}
	if kind == "presets" && r.Method == http.MethodGet {
		id := strings.TrimSuffix(name, ".png")
		if avatarIDs[id] == "" {
			http.NotFound(w, r)
			return
		}
		data, _ := avatarAssets.ReadFile("avatarassets/" + id + ".png")
		w.Header().Set("Content-Type", "image/png")
		w.Write(data)
		return
	}
	if (kind != "human" && kind != "agent") || len(name) > 255 || name == "" {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(h.dir, fmt.Sprintf("%x.png", sha256.Sum256([]byte(kind+":"+name))))
	if r.Method == http.MethodPut {
		if kind == "agent" {
			if user.Role != auth.RoleAdmin {
				httputil.WriteError(w, 403, "admin required")
				return
			}
		} else if kind != "human" || name != user.Username || !strings.HasPrefix(user.MatrixUserID, "@"+name+":") {
			httputil.WriteError(w, 403, "only your own avatar can be changed")
			return
		}
		data := avatarInput(w, r, kind)
		if len(data) == 0 {
			httputil.WriteError(w, 400, "invalid avatar")
			return
		}
		if err := storeAvatar(path, data); err != nil {
			httputil.WriteError(w, 503, "avatar storage unavailable")
			return
		}
		if kind == "agent" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		httputil.WriteJSON(w, 200, map[string]bool{"matrixSynced": h.sync(r, user.MatrixUserID, data)})
		return
	}
	data, err := os.ReadFile(path)
	id := avatarDefault(kind, name)
	if os.IsNotExist(err) {
		data, err = avatarAssets.ReadFile("avatarassets/" + id + ".png")
	}
	if err != nil {
		httputil.WriteError(w, 503, "avatar unavailable")
		return
	}
	if kind == "agent" && r.URL.Query().Get("motion") == "poses-v2" {
		if sheet, e := portraitSheet(path, data); e == nil {
			data = sheet
			w.Header().Set("x-agentteams-avatar-motion", "poses-v2")
		}
	}
	w.Header().Set("Content-Type", http.DetectContentType(data))
	w.Write(data)
}

func avatarInput(w http.ResponseWriter, r *http.Request, kind string) []byte {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		return nil
	}
	if strings.Split(r.Header.Get("Content-Type"), ";")[0] == "application/json" {
		var p struct{ Preset string }
		if json.Unmarshal(data, &p) != nil || avatarIDs[p.Preset] != kind {
			return nil
		}
		pngBytes, _ := avatarAssets.ReadFile("avatarassets/" + p.Preset + ".png")
		return pngBytes
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > 16000000 {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	var out bytes.Buffer
	if png.Encode(&out, img) != nil || out.Len() > 2<<20 {
		return nil
	}
	return out.Bytes()
}

func storeAvatar(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	// Match the owner of the shared directory for legacy Dashboard readers.
	if os.Geteuid() == 0 {
		info, statErr := os.Stat(dir)
		if statErr != nil {
			f.Close()
			return statErr
		}
		owner := info.Sys().(*syscall.Stat_t)
		if err = f.Chown(int(owner.Uid), int(owner.Gid)); err != nil {
			f.Close()
			return err
		}
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func (h avatarHandler) sync(r *http.Request, id string, data []byte) bool {
	client := http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	call := func(method, path, mime string, body []byte, result any) bool {
		req, err := http.NewRequestWithContext(r.Context(), method, strings.TrimRight(h.matrix, "/")+"/_matrix/"+path, bytes.NewReader(body))
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", r.Header.Get("Authorization"))
		req.Header.Set("Content-Type", mime)
		res, err := client.Do(req)
		if err != nil {
			return false
		}
		defer res.Body.Close()
		return res.StatusCode/100 == 2 && (result == nil || json.NewDecoder(io.LimitReader(res.Body, 8192)).Decode(result) == nil)
	}
	var upload struct {
		URI string `json:"content_uri"`
	}
	if !call("POST", "media/v3/upload", "image/png", data, &upload) || !strings.HasPrefix(upload.URI, "mxc://") {
		return false
	}
	body, _ := json.Marshal(map[string]string{"avatar_url": upload.URI})
	return call("PUT", "client/v3/profile/"+url.PathEscape(id)+"/avatar_url", "application/json", body, nil)
}
