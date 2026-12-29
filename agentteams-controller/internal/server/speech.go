package server

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

type speechHandler struct {
	key, endpoint, model string
	client               *http.Client
	slots                chan struct{}
}

func newSpeechHandler() *speechHandler {
	return &speechHandler{
		key:      strings.TrimSpace(os.Getenv("AGENTTEAMS_SPEECH_DASHSCOPE_API_KEY")),
		endpoint: "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions",
		model:    "qwen3-asr-flash",
		client: &http.Client{
			Timeout:       60 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		slots: make(chan struct{}, 4),
	}
}

// The native recorders emit a canonical 44-byte header without extra chunks.
func speechPCM(b []byte) bool {
	le := binary.LittleEndian
	return len(b) > 44 && len(b)%2 == 0 &&
		string(b[:4]) == "RIFF" && int(le.Uint32(b[4:])) == len(b)-8 &&
		string(b[8:16]) == "WAVEfmt " && le.Uint32(b[16:]) == 16 &&
		le.Uint16(b[20:]) == 1 && le.Uint16(b[22:]) == 1 &&
		le.Uint32(b[24:]) == 16000 && le.Uint32(b[28:]) == 32000 &&
		le.Uint16(b[32:]) == 2 && le.Uint16(b[34:]) == 16 &&
		string(b[36:40]) == "data" && int(le.Uint32(b[40:])) == len(b)-44
}

func (h *speechHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	actor := auth.CallerFromContext(r.Context())
	if actor == nil || actor.MatrixUserID == "" || !(actor.Role == auth.RoleAdmin || actor.Role == auth.RoleHuman && actor.HumanPermissionLevel == 2) {
		httputil.WriteError(w, 403, "speech access denied")
		return
	}
	if r.Method != "POST" {
		httputil.WriteJSON(w, 200, map[string]bool{"dashscopeAvailable": h.key != ""})
		return
	}
	if h.key == "" {
		httputil.WriteError(w, 503, "speech not configured")
		return
	}
	lang := r.URL.Query().Get("language")
	if lang == "" {
		lang = "zh"
	}
	if lang != "zh" && lang != "en" && lang != "auto" {
		httputil.WriteError(w, 400, "invalid language")
		return
	}
	if typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); typ != "audio/wav" {
		httputil.WriteError(w, 415, "WAV required")
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		httputil.WriteError(w, 429, "speech busy")
		return
	}
	audio, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 44+60*32000))
	if err != nil {
		httputil.WriteError(w, 413, "invalid recording length")
		return
	}
	if !speechPCM(audio) {
		httputil.WriteError(w, 400, "16 kHz mono PCM WAV required")
		return
	}
	input := map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(audio)}}
	payload := map[string]any{"model": h.model, "messages": []any{map[string]any{"role": "user", "content": []any{input}}}, "stream": false}
	if lang != "auto" {
		payload["asr_options"] = map[string]string{"language": lang}
	}
	data, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(r.Context(), "POST", h.endpoint, bytes.NewReader(data))
	if err != nil {
		httputil.WriteError(w, 503, "speech unavailable")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.key)
	resp, err := h.client.Do(req)
	if err != nil {
		httputil.WriteError(w, 502, "speech unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 {
		httputil.WriteError(w, 429, "speech busy")
		return
	}
	var result struct {
		Choices []struct{ Message struct{ Content string } }
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result) != nil {
		httputil.WriteError(w, 502, "speech failed")
		return
	}
	if len(result.Choices) == 0 || strings.TrimSpace(result.Choices[0].Message.Content) == "" {
		httputil.WriteError(w, 422, "no speech")
		return
	}
	httputil.WriteJSON(w, 200, map[string]string{"text": strings.TrimSpace(result.Choices[0].Message.Content)})
}
