package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
)

// Exercise the real provisioner request builders, then inspect the wire request.
func TestProvisionRoomVersions(t *testing.T) {
	for _, version := range []string{"10", "12"} {
		for _, kind := range []string{"worker", "team", "team-admin", "teami"} {
			t.Run(kind+"/v"+version, func(t *testing.T) {
				ctx := t.Context()
				fake := newFakeTeamMatrix()
				p := NewProvisioner(ProvisionerConfig{Matrix: fake, AdminUser: "admin", Gateway: fakeGateway{}, Creds: fakeCredentialStore{}, MatrixDomain: "localhost"})
				creator := "@admin:localhost"
				if kind == "teami" {
					if _, err := p.ProvisionManager(ctx, ManagerProvisionRequest{Name: "default"}); err != nil {
						t.Fatal(err)
					}
				} else if kind == "worker" {
					if _, err := p.ProvisionWorker(ctx, WorkerProvisionRequest{Name: "dev", Role: "worker", TeamName: "alpha", TeamLeaderName: "lead"}); err != nil {
						t.Fatal(err)
					}
				} else {
					req := TeamRoomRequest{TeamName: "alpha", LeaderName: "lead"}
					if kind == "team-admin" {
						creator = "@alice:localhost"
						req.AdminSpec = &v1.TeamAdminSpec{Name: "alice", MatrixUserID: creator}
						req.TeamAdminActorName = "alice"
						req.TeamAdminActorToken = "fixture"
						fake.tokenUsers["fixture"] = creator
					}
					if _, err := p.ProvisionTeamRooms(ctx, req); err != nil {
						t.Fatal(err)
					}
				}
				req := fake.createRooms[0]
				original := maps.Clone(req.PowerLevels)
				invites := slices.Clone(req.Invite)
				if original[creator] != 100 || (kind != "teami" && original["@lead:localhost"] != 100) || len(original) < 2 {
					t.Fatal("unexpected provisioner levels")
				}
				var creates int
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/_matrix/client/v3/login":
						fmt.Fprint(w, `{"access_token":"fixture","user_id":"@admin:localhost"}`)
					case "/_matrix/client/v3/capabilities":
						fmt.Fprintf(w, `{"capabilities":{"m.room_versions":{"default":"%s"}}}`, version)
					case "/_matrix/client/v3/account/whoami":
						fmt.Fprintf(w, `{"user_id":%q}`, creator)
					case "/_matrix/client/v3/createRoom":
						creates++
						var body struct {
							Preset  string
							Direct  bool   `json:"is_direct"`
							Alias   string `json:"room_alias_name"`
							Version string `json:"room_version"`
							Invite  []string
							Levels  struct{ Users map[string]int } `json:"power_level_content_override"`
						}
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Error(err)
						}
						if invalidCreator(version, body.Preset, creator, body.Invite, body.Levels.Users) {
							w.WriteHeader(400)
							fmt.Fprint(w, `{"errcode":"M_INVALID_PARAM","error":"creator user IDs are not allowed in the users field"}`)
							return
						}
						preset := "trusted_private_chat"
						if version == "12" {
							preset = "private_chat"
						}
						if body.Preset != preset || body.Direct != (kind == "teami") || body.Alias != req.RoomAliasName || body.Alias == "" {
							t.Errorf("unexpected preset/direct/alias: %+v", body)
						}
						want := maps.Clone(original)
						expectedInvites := slices.Clone(invites)
						if version == "12" {
							delete(want, creator)
							expectedInvites = slices.DeleteFunc(expectedInvites, func(id string) bool { return id == creator })
						}
						if body.Version != version || !maps.Equal(body.Levels.Users, want) || !slices.Equal(body.Invite, expectedInvites) {
							t.Errorf("unexpected room request %+v", body)
						}
						if creates == 1 {
							w.WriteHeader(429)
							fmt.Fprint(w, `{"errcode":"M_LIMIT_EXCEEDED","retry_after_ms":1}`)
							return
						}
						if creates > 2 {
							w.WriteHeader(400)
							fmt.Fprint(w, `{"errcode":"M_ROOM_IN_USE"}`)
							return
						}
						fmt.Fprint(w, `{"room_id":"!room:test"}`)
					case "/_matrix/client/v3/directory/room/#" + req.RoomAliasName + ":localhost":
						fmt.Fprint(w, `{"room_id":"!room:test"}`)
					case "/_matrix/client/v3/rooms/!room:test/state":
						fmt.Fprintf(w, `[{"type":"custom","content":{"room_version":1}},{"type":"m.room.create","state_key":"","sender":%q,"content":{"room_version":%q}}]`, creator, version)
					case "/_matrix/client/v3/rooms/!room:test/state/m.room.power_levels/":
						if r.Method != "GET" {
							t.Error("unexpected power rewrite")
						}
						users := maps.Clone(original)
						if version == "12" {
							delete(users, creator)
						}
						json.NewEncoder(w).Encode(map[string]any{"users": users})
					default:
						t.Errorf("unexpected request %s", r.URL.Path)
						w.WriteHeader(404)
					}
				}))
				defer server.Close()
				mx := matrix.NewTuwunelClient(matrix.Config{ServerURL: server.URL, Domain: "localhost", AdminUser: "admin", AdminPassword: "fixture"}, server.Client())
				if room, err := mx.CreateRoom(ctx, req); err == nil || !strings.Contains(err.Error(), "HTTP 429") || room != nil || creates != 1 {
					t.Fatalf("expected rate limit, got %v %v", room, err)
				}
				for _, fresh := range []bool{true, false} {
					room, err := mx.CreateRoom(ctx, req)
					if err != nil || room.Created != fresh || room.RoomID != "!room:test" {
						t.Fatalf("fresh=%v room=%v err=%v", fresh, room, err)
					}
				}
				if !maps.Equal(original, req.PowerLevels) || !slices.Equal(invites, req.Invite) {
					t.Fatal("mutated request on retry")
				}
				if kind == "team-admin" {
					provisioner := NewProvisioner(ProvisionerConfig{Matrix: mx, AdminUser: "admin"})
					if err := provisioner.ensureExistingRoomTeamAdminPower(ctx, "!room:test", creator, TeamRoomRequest{TeamAdminActorToken: req.CreatorToken}); err != nil {
						t.Fatal(err)
					}
					if err := provisioner.EnsureRoomPowerLevel(ctx, "!room:test", creator, 100, req.CreatorToken, ""); err != nil {
						t.Fatal(err)
					}
					if version == "12" && provisioner.EnsureRoomPowerLevel(ctx, "!room:test", creator, 50, req.CreatorToken, "") == nil {
						t.Fatal("cannot demote an implicit creator")
					}
					if implicit, err := mx.HasImplicitPower(ctx, "!room:test", "@other:localhost", req.CreatorToken); err != nil || implicit {
						t.Fatal("unrelated user treated as creator", err)
					}
				}
			})
		}
	}
}

// Tuwunel create.rs: trusted invitees become additional_creators in v12.
// A users override replaces the users map, not the creator set.
func invalidCreator(version, preset, sender string, invite []string, users map[string]int) bool {
	if version != "12" {
		return false
	}
	creators := []string{sender}
	if preset == "trusted_private_chat" {
		creators = append(creators, invite...)
	}
	for _, id := range creators {
		if _, listed := users[id]; listed {
			return true
		}
	}
	return false
}

func TestTuwunelPresetOverrides(t *testing.T) {
	const sender = "@a:test"
	for _, kind := range []string{"worker", "team", "teami", "task"} {
		peer := "@" + kind + ":test"
		for _, version := range []string{"10", "12"} {
			for _, preset := range []string{"trusted_private_chat", "private_chat"} {
				for _, mode := range []string{"absent", "empty", "peer", "sender", "other"} {
					t.Run(kind+"/"+version+"/"+preset+"/"+mode, func(t *testing.T) {
						users := map[string]map[string]int{"empty": {}, "peer": {peer: 100}, "sender": {sender: 100}, "other": {"@other:test": 100}}[mode]
						if kind == "worker" && mode == "peer" {
							users[peer] = 0
						}
						reject := version == "12" && (mode == "sender" || (mode == "peer" && preset == "trusted_private_chat"))
						if invalidCreator(version, preset, sender, []string{peer}, users) != reject {
							t.Fatal("unexpected creator validation")
						}
					})
				}
			}
		}
	}
}
