package service

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"k8s.io/client-go/kubernetes/fake"
)

type teamiMatrix struct {
	*fakeTeamMatrix
	profiles []string
	title    string
}

func (m *teamiMatrix) SetDisplayName(_ context.Context, id, token, name string) error {
	m.profiles = append(m.profiles, id+" "+name)
	return nil
}

func (m *teamiMatrix) GetRoomState(context.Context, string, string, string, string) (map[string]any, error) {
	return map[string]any{"name": m.title}, nil
}

func TestTeamiAccountLifecycle(t *testing.T) {
	ctx := context.Background()
	for _, legacy := range []bool{false, true} {
		for _, store := range []CredentialStore{
			&FileCredentialStore{Dir: t.TempDir()},
			&SecretCredentialStore{Client: fake.NewSimpleClientset(), Namespace: "default"},
		} {
			want := "teami"
			if legacy {
				want = "manager"
				if err := store.Save(ctx, "default", &WorkerCredentials{MatrixToken: "old-token"}); err != nil {
					t.Fatal(err)
				}
			}
			m := &teamiMatrix{fakeTeamMatrix: newFakeTeamMatrix(), title: "Manager: default"}
			start := func() *Provisioner {
				creds, err := store.Load(ctx, "default")
				if err != nil {
					t.Fatal(err)
				}
				name, err := ManagerLocalpart(creds, "")
				if err != nil || name != want {
					t.Fatalf("identity=%s want %s err=%v", name, want, err)
				}
				p := NewProvisioner(ProvisionerConfig{ManagerLocalpart: name, Matrix: m, Gateway: fakeGateway{}, Creds: store, AdminUser: "admin"})
				p.matrixConfig.AppServiceEnabled = true
				return p
			}
			p := start()
			if legacy {
				if _, err := p.RefreshManagerCredentials(ctx, "default"); err != nil {
					t.Fatal(err)
				}
			} else {
				result, err := p.ProvisionManager(ctx, ManagerProvisionRequest{Name: "default"})
				if err != nil {
					t.Fatal(err)
				}
				if result.MatrixUserID != m.UserID(want) || m.createRooms[0].Name != "Teami" {
					t.Fatal("wrong new Manager identity")
				}
			}
			if !reflect.DeepEqual(m.profiles, []string{m.UserID(want) + " Teami"}) {
				t.Fatalf("profiles=%v", m.profiles)
			}
			p = start()
			refreshed, err := p.ForceRefreshManagerMatrixToken(ctx, "default")
			if err != nil || refreshed.MatrixToken != "as-token-"+want {
				t.Fatalf("wrong account after restart: %v", err)
			}
			p.SyncManagerRoomName(ctx, "!old", "token")
			p.SyncManagerRoomName(ctx, "!old", "token")
			m.title = "My notes"
			p.SyncManagerRoomName(ctx, "!custom", "token")
			if len(m.roomNames) != 1 || m.roomNames[0].name != "Teami" {
				t.Fatalf("room updates=%v", m.roomNames)
			}
			gen := agentconfig.NewGenerator(agentconfig.Config{MatrixDomain: "localhost", ManagerLocalpart: want})
			for _, name := range []string{"manager", "alice"} {
				ch := gen.WorkerMatrixChannel(agentconfig.WorkerConfigRequest{WorkerName: name})
				if ch["groupAllowFrom"].([]string)[0] != m.UserID(want) || (name == "manager" && ch["userId"] != m.UserID(want)) {
					t.Fatal("wrong Matrix channel identity")
				}
			}
		}
	}
}

func TestTeamiQwenPawPolicy(t *testing.T) {
	for _, tc := range []struct {
		account, role string
		team, allow   bool
	}{
		{"manager", "worker", false, false},
		{"teami", "worker", false, true},
		{"teami", "team_leader", true, true},
		{"teami", "worker", true, false},
		{"teami", "manager", false, false},
	} {
		d := &Deployer{agentConfig: agentconfig.NewGenerator(agentconfig.Config{ManagerLocalpart: tc.account, MatrixDomain: "localhost"})}
		doc := memberRuntimeConfigDocument{Member: memberRuntimeConfigMember{Role: tc.role, Runtime: "qwenpaw"}}
		if tc.team {
			doc.Team = &memberRuntimeConfigTeam{Name: "team"}
		}
		if err := d.projectRuntimeMatrixTransport(context.Background(), "member", &doc, nil); err != nil {
			t.Fatal(err)
		}
		policy := doc.Desired.ChannelPolicy
		if !tc.allow {
			if policy != nil {
				t.Fatalf("unexpected permissions for %+v", tc)
			}
			continue
		}
		if policy == nil || !reflect.DeepEqual(policy.GroupAllowExtra, []string{"teami"}) || !reflect.DeepEqual(policy.DmAllowExtra, []string{"teami"}) || !reflect.DeepEqual(policy.GroupDenyExtra, []string{"manager"}) || !reflect.DeepEqual(policy.DmDenyExtra, []string{"manager"}) {
			t.Fatalf("incorrect permissions for %+v: %+v", tc, policy)
		}
	}
}

func TestTeamiStatusRecovery(t *testing.T) {
	for _, want := range []string{"manager", "teami"} {
		got, err := ManagerLocalpart(nil, "@"+want+":localhost:8080")
		if err != nil || got != want {
			t.Fatalf("recover %q: got %q, %v", want, got, err)
		}
	}
	if _, err := ManagerLocalpart(&WorkerCredentials{ManagerLocalpart: "teami"}, "@manager:localhost"); err == nil {
		t.Fatal("conflicting identity must not be used")
	}
}

func TestTeamiOnboarding(t *testing.T) {
	body := renderManagerWelcomeBody("zh", "Asia/Shanghai")
	if !strings.Contains(body, "Your fixed name is Teami") || strings.Contains(body, "like to call you") {
		t.Fatal("onboarding must keep the fixed name")
	}
}
