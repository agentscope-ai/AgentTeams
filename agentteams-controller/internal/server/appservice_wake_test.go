package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestWakeTargetsRejectImplicitSystemAndMalformedMessages(t *testing.T) {
	for _, content := range []string{
		`{"msgtype":"m.text","body":"/status"}`,
		`{"msgtype":"m.text","body":"update","m.new_content":{}}`,
		`{"msgtype":"m.text","body":"progress","org.agentteams.progress_only":true}`,
		`{"msgtype":"m.text","body":"internal","org.agentteams.coordination":{}}`,
		`{"msgtype":"m.text","body":"everyone","m.mentions":{"room":true}}`,
		`{"msgtype":"m.text","body":"invalid","m.mentions":{"user_ids":[""]}}`,
	} {
		event := matrixEvent{Type: "m.room.message"}
		if err := json.Unmarshal([]byte(content), &event.Content); err != nil {
			t.Fatal(err)
		}
		if targets := event.wakeTargets(); len(targets) != 0 {
			t.Errorf("unexpected targets %q for %s", targets, content)
		}
	}
}

type wakeMatrix struct{ matrix.Client }

func (wakeMatrix) ControllerAdminToken(context.Context) (string, error) { return "test", nil }

type wakeStore struct {
	*ossfake.Memory
	reads atomic.Int32
}

func (s *wakeStore) GetObject(ctx context.Context, key string) ([]byte, error) {
	s.reads.Add(1)
	return s.Memory.GetObject(ctx, key)
}

func TestIndexedWakeBurst(t *testing.T) {
	ctx := t.Context()
	var lookups, writes atomic.Int32
	var unavailable atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		if unavailable.Load() {
			w.WriteHeader(503)
			return
		}
		if r.URL.EscapedPath() == taskRoomPath("!topic:test", "archive") {
			fmt.Fprint(w, `{"room_meta":{"roomKind":"assistant_topic","assistantId":"@lead:test","ownerId":"@alice:test"}}`)
			return
		}
		fmt.Fprint(w, `{"is_task_room":true,"room_meta":{"roomKind":"task_room","teamName":"alpha","taskId":"main1"}}`)
	}))
	defer api.Close()
	store := &wakeStore{Memory: ossfake.NewMemory()}
	recipient := service.TeamAssistantRecipient("@alice:test", "human-id")
	key := service.AssistantTopicKey("teams/alpha/roles/leader/users/"+recipient, "!dm:test", "@lead:test", "worker-id")
	if err := store.PutObject(ctx, key, []byte(`[{"roomId":"!topic:test"}]`)); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObject(ctx, "teams/alpha/shared/tasks/main1/meta.json", []byte(`{"task_id":"main1","task_kind":"main","room_id":"!task:test"}`)); err != nil {
		t.Fatal(err)
	}
	sleeping := "Sleeping"
	worker := &v1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "lead", Namespace: "default", UID: "worker-id"}}
	worker.Status.MatrixUserID, worker.Spec.State = "@lead:test", &sleeping
	worker.Status.RoomID = "!private:test"
	human := &v1.Human{ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: "default", UID: "human-id"}}
	human.Status.MatrixUserID = "@alice:test"
	team := &v1.Team{ObjectMeta: metav1.ObjectMeta{Name: "alpha", Namespace: "default"}}
	team.Spec.Admin = &v1.TeamAdminSpec{Name: "alice"}
	team.Spec.WorkerMembers = []v1.TeamWorkerRef{{Name: "lead", Role: "team_leader"}}
	team.Status.TeamRoomID, team.Status.LeaderDMRoomID = "!team:test", "!dm:test"
	team.Status.AssistantRecipient = recipient
	team.Status.Members = []v1.TeamMemberStatus{{Name: "lead", Role: "team_leader", MatrixUserID: "@lead:test"}}
	dev := &v1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "dev", Namespace: "default", UID: "dev-id"}}
	dev.Status.MatrixUserID, dev.Spec.State = "@dev:test", &sleeping
	team.Spec.WorkerMembers = append(team.Spec.WorkerMembers, v1.TeamWorkerRef{Name: "dev", Role: "worker"})
	team.Status.Members = append(team.Status.Members, v1.TeamMemberStatus{Name: "dev", Role: "worker", MatrixUserID: "@dev:test"})
	var stale atomic.Pointer[v1.Worker]
	k := wakeTestClient(newAppserviceTestScheme(t)).WithStatusSubresource(worker, dev).
		WithObjects(team, human, worker, dev).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if snapshot := stale.Load(); snapshot != nil {
					snapshot.DeepCopyInto(obj.(*v1.Worker))
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if obj.(*v1.Worker).Spec.DesiredState() == "Running" {
					writes.Add(1)
				}
				return c.Update(ctx, obj, opts...)
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if new(client.ListOptions).ApplyOptions(opts).FieldSelector == nil {
					t.Error("unindexed list")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	rooms := matrix.NewRoomLifecycleClient(api.URL, wakeMatrix{})
	h := NewAppserviceHandler("token", service.NewMessageWakeRouter(k, "default", rooms, store))
	now := time.Now()
	h.now = func() time.Time { return now }
	deliver := func(room, sender, id string, status int, target ...string) {
		event := matrixEvent{RoomID: room, Type: "m.room.message", Sender: sender, EventID: id}
		event.Content.Body, event.Content.MsgType = "进度如何？", "m.text"
		if len(target) > 0 {
			event.Content.Mentions = &struct {
				UserIDs []string `json:"user_ids"`
				Room    bool     `json:"room,omitempty"`
			}{UserIDs: target}
		}
		req := httptest.NewRequest("PUT", "/transactions/t", txnBody(t, []matrixEvent{event}))
		req.Header.Set("Authorization", "Bearer token")
		rec := httptest.NewRecorder()
		h.HandleTransactions(rec, req)
		if rec.Code != status {
			t.Errorf("event %s got %d, want %d", id, rec.Code, status)
		}
	}
	sleep := func() {
		if err := k.Get(ctx, client.ObjectKeyFromObject(worker), worker); err != nil {
			t.Fatal(err)
		}
		worker.Spec.State = &sleeping
		if err := k.Update(ctx, worker); err != nil {
			t.Fatal(err)
		}
	}
	deliver("!task:test", "@bot:test", "$bot", 200)
	if lookups.Load() != 0 || writes.Load() != 0 {
		t.Fatal("non-human triggered wake checks")
	}
	unavailable.Store(true)
	deliver("!task:test", "@alice:test", "$retry", 503)
	unavailable.Store(false)
	snapshot := &v1.Worker{}
	if err := k.Get(ctx, client.ObjectKeyFromObject(worker), snapshot); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() { deliver("!task:test", "@alice:test", fmt.Sprintf("$burst%d", i), 200) })
	}
	wg.Wait()
	stale.Store(snapshot)
	deliver("!task:test", "@alice:test", "$stale", 200)
	stale.Store(nil)
	for i := range 60 {
		now = now.Add(3 * time.Second)
		deliver("!task:test", "@alice:test", fmt.Sprintf("$follow%d", i), 200)
	}
	if lookups.Load() != 2 || writes.Load() != 1 || store.reads.Load() != 1 {
		t.Fatalf("including one injected failure: Matrix=%d writes=%d OSS=%d", lookups.Load(), writes.Load(), store.reads.Load())
	}
	unavailable.Store(true)
	for _, room := range []string{"!private:test", "!team:test", "!dm:test"} {
		deliver(room, "@alice:test", "$awake"+room, 200)
	}
	if lookups.Load() != 2 || writes.Load() != 1 || store.reads.Load() != 1 {
		t.Fatal("awake Worker in a known room caused remote I/O")
	}
	unavailable.Store(false)
	sleep()
	deliver("!task:test", "@alice:test", "$burst1", 200)
	if writes.Load() != 1 {
		t.Fatal("duplicate woke Worker after resleep")
	}
	deliver("!task:test", "@alice:test", "$retry", 200)
	if writes.Load() != 2 || lookups.Load() != 2 || store.reads.Load() != 2 {
		t.Fatal("redelivery failed to reuse room hint and revalidate ownership after sleep")
	}
	now = now.Add(6 * time.Minute)
	deliver("!task:test", "@alice:test", "$expired", 200)
	if lookups.Load() != 3 || store.reads.Load() != 2 {
		t.Fatal("expired hint must refresh without re-reading task data for an awake Leader")
	}
	sleep()
	deliver("!foreign:test", "@alice:test", "$forged", 200)
	if writes.Load() != 2 {
		t.Fatal("untrusted room metadata bypassed task ownership")
	}
	for i, room := range []string{"!team:test", "!dm:test", "!topic:test", "!private:test"} {
		sleep()
		deliver(room, "@alice:test", "$"+room, 200)
		if writes.Load() != int32(3+i) {
			t.Fatalf("missing wake for %s", room)
		}
	}

	sleep()
	deliver("!foreign:test", "@worker:test", "$foreign-mention", 200, "@lead:test")
	deliver("!task:test", "@alice:test", "$other-target", 200, "@another:test")
	if writes.Load() != 6 {
		t.Fatal("explicit mention bypassed task ownership or changed the target")
	}
	deliver("!task:test", "@worker:test", "$handoff", 200, "@lead:test")
	if writes.Load() != 7 {
		t.Fatal("Worker handoff did not wake the mentioned task Leader")
	}
	sleep()
	deliver("!task:test", "@alice:test", "$supplement", 200, "@lead:test")
	if writes.Load() != 8 {
		t.Fatal("explicit Human mention did not wake the task Leader")
	}

	sleep()
	deliver("!task:test", "@lead:test", "$worker", 200, "@dev:test")
	if err := k.Get(ctx, client.ObjectKeyFromObject(dev), dev); err != nil || dev.Spec.DesiredState() != "Running" || writes.Load() != 9 {
		t.Fatal("directed task message must wake the named Worker only")
	}
}
