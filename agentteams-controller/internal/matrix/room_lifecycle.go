package matrix

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// RoomLifecycleClient accesses the homeserver's room lifecycle endpoints.
// Never forward the caller's or controller's credentials on redirects.
type RoomLifecycleClient struct {
	serverURL string
	http      *http.Client
	client    Client
}

func NewRoomLifecycleClient(serverURL string, client Client) *RoomLifecycleClient {
	return &RoomLifecycleClient{
		serverURL: strings.TrimRight(serverURL, "/"),
		client:    client,
		http:      &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (h *RoomLifecycleClient) AdminToken(ctx context.Context) (string, error) {
	provider, ok := h.client.(interface {
		ControllerAdminToken(context.Context) (string, error)
	})
	if !ok {
		return "", fmt.Errorf("Matrix administration is unavailable")
	}
	return provider.ControllerAdminToken(ctx)
}

func (h *RoomLifecycleClient) Request(ctx context.Context, token, method, path string) (int, []byte, error) {
	if token == "" || h.serverURL == "" {
		return 0, nil, fmt.Errorf("Matrix is not configured")
	}
	req, err := http.NewRequestWithContext(ctx, method, h.serverURL+path, bytes.NewBufferString("{}"))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := h.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	return res.StatusCode, body, err
}

func RoomLifecyclePath(room, action string) string {
	return "/_matrix/client/unstable/org.agentteams/rooms/" + url.PathEscape(room) + "/" + action
}

// RoomMetadata identifies a possible owner. Callers must verify ownership
// against the current team and storage records before acting.
type RoomMetadata struct {
	IsTask   bool           `json:"is_task_room"`
	Archived bool           `json:"archived"`
	Meta     map[string]any `json:"room_meta"`
}

func (h *RoomLifecycleClient) LookupRoom(ctx context.Context, room string) (RoomMetadata, error) {
	var state RoomMetadata
	token, err := h.AdminToken(ctx)
	if err != nil {
		return state, err
	}
	code, body, err := h.Request(ctx, token, http.MethodGet, RoomLifecyclePath(room, "archive"))
	if err != nil || code == http.StatusNotFound {
		return state, err
	}
	if code != http.StatusOK {
		return state, fmt.Errorf("Matrix room lookup returned HTTP %d", code)
	}
	err = json.Unmarshal(body, &state)
	return state, err
}
