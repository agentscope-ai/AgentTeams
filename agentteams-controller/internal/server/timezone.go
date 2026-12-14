package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type timezoneHandler struct {
	deps       ServerDeps
	actorToken func(context.Context, *http.Request, *auth.CallerIdentity) (string, error)
}

func validTimezone(zone string) bool {
	if zone == "" || zone == "Local" || len(zone) > 128 || strings.ContainsAny(zone, "\\\x00") {
		return false
	}
	_, err := time.LoadLocation(zone)
	return err == nil
}

// A service account may resolve a participant only in a currently shared room.
func (h *timezoneHandler) sharedRoom(r *http.Request, c *auth.CallerIdentity, room, sender string) bool {
	if !strings.HasPrefix(room, "!") || !strings.HasPrefix(sender, "@") || len(room) > 255 || len(sender) > 255 || strings.ContainsAny(room, " /\\\r\n\t") || h.deps.MatrixClient == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	token, err := h.actorToken(ctx, r, c)
	if err != nil || token == "" {
		return false
	}
	rooms, err := h.deps.MatrixClient.ListJoinedRooms(ctx, token)
	if err != nil || !slices.Contains(rooms, room) {
		return false
	}
	members, err := h.deps.MatrixClient.ListRoomMembersWithToken(ctx, room, token)
	if err != nil {
		return false
	}
	for _, m := range members {
		if m.UserID == sender && m.Membership == "join" {
			return true
		}
	}
	return false
}

func (h *timezoneHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	c := auth.CallerFromContext(r.Context())
	if c == nil {
		httputil.WriteError(w, 403, "identity required")
		return
	}
	user := c.MatrixUserID
	q := r.URL.Query()
	switch c.Role {
	case auth.RoleAdmin, auth.RoleHuman:
		if user == "" || len(q) != 0 {
			httputil.WriteError(w, 403, "own Matrix account required")
			return
		}
	case auth.RoleWorker, auth.RoleTeamLeader, auth.RoleManager:
		user = q.Get("sender")
		if r.Method != http.MethodGet || (len(q) > 0 && !h.sharedRoom(r, c, q.Get("room"), user)) {
			httputil.WriteError(w, 403, "shared room required")
			return
		}
	default:
		httputil.WriteError(w, 403, "unsupported identity")
		return
	}
	fallback := h.deps.DefaultTimezone
	if !validTimezone(fallback) {
		fallback = "UTC"
	}
	zone := ""
	if user != "" {
		var in struct {
			Timezone *string `json:"timezone"`
		}
		if r.Method == http.MethodPut {
			d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			d.DisallowUnknownFields()
			if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || in.Timezone == nil || (*in.Timezone != "" && !validTimezone(*in.Timezone)) {
				httputil.WriteError(w, 400, "expected an IANA timezone or empty string")
				return
			}
		}
		// Scope to the installation and full MXID. Keep the ConfigMap name
		// DNS-safe and under the single-label limit.
		digest := sha256.Sum256([]byte(h.deps.ControllerName + "\x00" + user))
		key := fmt.Sprintf("chat-tz-%x", digest[:24])
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: h.deps.Namespace, Name: key}}
		reader := h.deps.APIReader
		if reader == nil {
			reader = h.deps.Client
		}
		ctx := r.Context()
		err := reader.Get(ctx, client.ObjectKeyFromObject(cm), cm)
		missing := apierrors.IsNotFound(err)
		if err != nil && !missing {
			httputil.WriteError(w, 503, "timezone unavailable")
			return
		}
		zone = cm.Data["timezone"]
		if in.Timezone != nil && *in.Timezone != zone {
			zone = *in.Timezone
			if cm.Data == nil {
				cm.Data = make(map[string]string)
			}
			cm.Data["timezone"] = zone
			if missing {
				err = h.deps.Client.Create(ctx, cm)
			} else {
				err = h.deps.Client.Update(ctx, cm)
			}
			if err != nil {
				httputil.WriteError(w, 503, "timezone not saved")
				return
			}
		}
	}
	effective := zone
	if !validTimezone(effective) {
		effective = fallback
	}
	httputil.WriteJSON(w, 200, map[string]string{"timezone": zone, "defaultTimezone": fallback, "effectiveTimezone": effective})
}
