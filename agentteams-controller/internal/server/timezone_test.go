package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type tzMatrix struct{ matrix.Client }

func (tzMatrix) ListJoinedRooms(context.Context, string) ([]string, error) {
	return []string{"!r:s"}, nil
}
func (tzMatrix) ListRoomMembersWithToken(context.Context, string, string) ([]matrix.RoomMember, error) {
	return []matrix.RoomMember{{UserID: "@a:s", Membership: "join"}, {UserID: "@b:s", Membership: "invite"}}, nil
}

func TestDynamicTimezone(t *testing.T) {
	c := fake.NewClientBuilder().Build()
	h := timezoneHandler{deps: ServerDeps{Client: c, APIReader: c, Namespace: "default", DefaultTimezone: "Asia/Shanghai", MatrixClient: tzMatrix{}}, actorToken: func(context.Context, *http.Request, *auth.CallerIdentity) (string, error) { return "bot", nil }}
	a := auth.CallerIdentity{Role: auth.RoleAdmin, MatrixUserID: "@a:s"}
	b := auth.CallerIdentity{Role: auth.RoleHuman, MatrixUserID: "@b:s"}
	bot := auth.CallerIdentity{Role: auth.RoleWorker}
	check := func(id auth.CallerIdentity, q, body string, status int, want string) {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "PUT"
		}
		r := httptest.NewRequest(method, "/api/v1/chat/timezone"+q, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &id)))
		if w.Code != status || (want != "" && !strings.Contains(w.Body.String(), `"effectiveTimezone":"`+want+`"`)) {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	q := "?room=!r:s&sender=@a:s"
	check(a, "", "", 200, "Asia/Shanghai")
	check(a, "", `{"timezone":"America/New_York"}`, 200, "America/New_York")
	check(bot, q, "", 200, "America/New_York")
	check(b, "", "", 200, "Asia/Shanghai")
	check(b, q, "", 403, "")
	check(bot, "?room=!r:s&sender=@b:s", "", 403, "")
	check(bot, "?room=!other:s&sender=@a:s", "", 403, "")
	check(bot, "", `{"timezone":"UTC"}`, 403, "")
	for _, bad := range []string{`{}`, `{"timezone":"Local"}`, `{"timezone":"Invalid/Zone"}`, `{"timezone":"UTC","sender":"@b:s"}`} {
		check(a, "", bad, 400, "")
	}
	check(a, "", `{"timezone":"Asia/Tokyo"}`, 200, "Asia/Tokyo")
	check(bot, q, "", 200, "Asia/Tokyo")
	check(a, "", `{"timezone":""}`, 200, "Asia/Shanghai")
	check(bot, q, "", 200, "Asia/Shanghai")
	h.deps.DefaultTimezone = "bad"
	check(bot, "", "", 200, "UTC")
}
