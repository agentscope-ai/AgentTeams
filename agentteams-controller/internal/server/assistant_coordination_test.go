package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"k8s.io/apimachinery/pkg/types"
)

func assistantFixture(t *testing.T, runtime string) (*CoordinationHandler, *authpkg.CallerIdentity, assistantRoute) {
	t.Helper()
	h, _ := coordinationFixture(t)
	var team v1.Team
	key := types.NamespacedName{Namespace: "default", Name: "alpha"}
	if err := h.deps.Client.Get(t.Context(), key, &team); err != nil {
		t.Fatal(err)
	}
	team.Spec.Admin = &v1.TeamAdminSpec{Name: "alice", MatrixUserID: "@alice:test"}
	team.Status.LeaderDMRoomID = "!assistant:test"
	if err := h.deps.Client.Update(t.Context(), &team); err != nil {
		t.Fatal(err)
	}
	var worker v1.Worker
	if err := h.deps.Client.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "lead-cr"}, &worker); err != nil {
		t.Fatal(err)
	}
	worker.Spec.Runtime = runtime
	if err := h.deps.Client.Update(t.Context(), &worker); err != nil {
		t.Fatal(err)
	}
	h.assistant = NewAssistantHandler(h.deps)
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha"}
	route, err := h.assistant.routeFor(t.Context(), caller, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	return h, caller, route
}

func TestAssistantUsesOneTeamsProtocolForEveryHarness(t *testing.T) {
	for _, runtime := range []string{"openclaw", "qwenpaw", "hermes", "deepseek-harness", "openhuman", "codex"} {
		t.Run(runtime, func(t *testing.T) {
			h, caller, route := assistantFixture(t, runtime)
			state, err := h.assistant.contextState(t.Context(), route)
			if err != nil {
				t.Fatal(err)
			}
			input := coordinationEvent{Kind: "assistant_digest", DeliveryID: route.owner, OriginEventID: assistantRequestID(state), SourceRoute: map[string]any{"team": "alpha"}, Text: "untrusted", TaskID: "must-not-become-a-task"}
			first, err := h.enqueue(t.Context(), input, caller)
			if err != nil {
				t.Fatal(err)
			}
			retry, err := h.enqueue(t.Context(), input, caller)
			if err != nil || !retry.Reused || first.EventID != retry.EventID {
				t.Fatal("duplicate Teams wake", retry, err)
			}
			operatorRequest := withCaller(httptest.NewRequest("GET", "/api/v1/coordination/events/"+first.EventID, nil), &authpkg.CallerIdentity{Role: authpkg.RoleAdmin})
			operatorRequest.SetPathValue("id", first.EventID)
			operatorResponse := httptest.NewRecorder()
			h.GetEvent(operatorResponse, operatorRequest)
			if operatorResponse.Code != 200 {
				t.Fatal("operator cannot inspect its scheduled delivery", operatorResponse.Code)
			}
			var delivery coordinationDelivery
			b, err := h.deps.OSS.GetObject(t.Context(), coordinationPending+first.EventID+".json")
			if err != nil || json.Unmarshal(b, &delivery) != nil {
				t.Fatal("missing durable admission", err)
			}
			if delivery.Transport != "matrix" || delivery.Event.TaskID != "" || delivery.Event.Text == "untrusted" {
				t.Fatal("runtime-specific or caller supplied execution", delivery)
			}
			wakes, reminders := 0, 0
			h.assistant.send = func(_ context.Context, kind, name, room, txn string, content map[string]any) (string, error) {
				if room != route.room {
					t.Fatal("wrong conversation")
				}
				if content["org.agentteams.coordination"] != nil {
					wakes++
					if content["msgtype"] != "m.notice" {
						t.Fatal("background wake can notify the Human", content)
					}
					if content["m.mentions"] == nil {
						t.Fatal("Teams wake lost recipient mention")
					}
					return "$wake", nil
				}
				reminders++
				return "$reminder", nil
			}
			h.advance(t.Context(), &delivery, func() error { return nil })
			h.advance(t.Context(), &delivery, func() error { return nil })
			if wakes != 1 || delivery.Status != "running" {
				t.Fatal("wake duplicated or reported as user delivery", wakes, delivery.Status)
			}
			message, _ := json.Marshal(assistantReceipt{Owner: route.owner, RequestID: input.OriginEventID, Text: "已核实的摘要", Summary: "用户上下文"})
			r := withCaller(httptest.NewRequest("POST", "/api/v1/assistant/messages?team=alpha", strings.NewReader(string(message))), caller)
			w := httptest.NewRecorder()
			h.assistant.Send(w, r)
			if w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			h.advance(t.Context(), &delivery, func() error { return nil })
			if delivery.Status != "completed" || delivery.UserEventID != "$reminder" || reminders != 1 {
				t.Fatal("missing real send receipt", delivery)
			}
		})
	}
}

func TestAssistantDisableInvalidatesQueuedWake(t *testing.T) {
	h, caller, route := assistantFixture(t, "qwenpaw")
	state, _ := h.assistant.contextState(t.Context(), route)
	e, err := h.resolveAssistant(t.Context(), coordinationEvent{Kind: "assistant_digest", DeliveryID: route.owner, OriginEventID: assistantRequestID(state), SourceRoute: map[string]any{"team": "alpha"}}, caller)
	if err != nil {
		t.Fatal(err)
	}
	state.Enabled = false
	b, _ := json.Marshal(state)
	if err := h.deps.OSS.PutObject(t.Context(), path.Join(route.prefix, "context.json"), b); err != nil {
		t.Fatal(err)
	}
	h.assistant.send = func(context.Context, string, string, string, string, map[string]any) (string, error) {
		t.Fatal("disabled wake was sent")
		return "", nil
	}
	d := coordinationDelivery{Event: e, Status: "queued"}
	h.advance(t.Context(), &d, func() error { return nil })
	if d.Status != "ignored" {
		t.Fatal("disabled work remains executable", d.Status)
	}
}

func TestTeamReminderChecksDeploymentContextWithOrWithoutAdditionalResponsibilities(t *testing.T) {
	h, caller, route := assistantFixture(t, "codex")
	ctx := t.Context()
	const repository = "acme/engineering"
	state, err := h.assistant.contextState(ctx, route)
	if err != nil {
		t.Fatal(err)
	}
	input := coordinationEvent{Kind: "assistant_digest", DeliveryID: route.owner, OriginEventID: assistantRequestID(state), SourceRoute: map[string]any{"team": "alpha"}}

	for _, responsibilities := range []string{"", "留意验收和回归进度", ""} {
		update, _ := json.Marshal(map[string]string{"leaderResponsibilities": responsibilities, "githubRepository": repository})
		req := httptest.NewRequest("PUT", "/api/v1/teams/alpha", strings.NewReader(string(update)))
		req.SetPathValue("name", "alpha")
		w := httptest.NewRecorder()
		NewResourceHandler(h.deps.Client, "default", nil, "", nil).UpdateTeam(w, req)
		if w.Code != 200 || !strings.Contains(w.Body.String(), repository) || responsibilities != "" && !strings.Contains(w.Body.String(), responsibilities) {
			t.Fatalf("save team responsibilities: %d %s", w.Code, w.Body)
		}

		req = withCaller(httptest.NewRequest("GET", "/api/v1/assistant/context?team=alpha", nil), caller)
		w = httptest.NewRecorder()
		h.assistant.Context(w, req)
		var view struct {
			GitHubRepository       string           `json:"githubRepository"`
			LeaderResponsibilities *string          `json:"leaderResponsibilities"`
			Context                assistantContext `json:"context"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &view); w.Code != 200 || err != nil ||
			view.GitHubRepository != repository || view.LeaderResponsibilities == nil || *view.LeaderResponsibilities != responsibilities ||
			view.Context.EverySeconds != assistantDefaultInterval {
			t.Fatalf("current responsibilities and reminder schedule: %d %s (%v)", w.Code, w.Body, err)
		}

		resolved, err := h.resolveAssistant(ctx, input, caller)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(resolved.Text, repository) || strings.Contains(resolved.Text, "AGENTS.md") {
			t.Fatal("the reminder instructions must stay generic")
		}
		for _, instruction := range []string{"githubRepository", "leaderResponsibilities", "even when leaderResponsibilities is empty", "new Issues", "read the Issue body", "agt get tasks --team alpha", "recent conversation", "start with a short analysis summary", "question ending in a question mark", "no choice list"} {
			if !strings.Contains(resolved.Text, instruction) {
				t.Errorf("missing team reminder instruction %q", instruction)
			}
		}
	}
}

func TestAssistantControllerSchedulesOnlyDueWorkOnce(t *testing.T) {
	h, _, route := assistantFixture(t, "qwenpaw")
	var team v1.Team
	if err := h.deps.Client.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "alpha"}, &team); err != nil {
		t.Fatal(err)
	}
	team.Spec.HeartbeatEvery = "5m"
	if err := h.deps.Client.Update(t.Context(), &team); err != nil {
		t.Fatal(err)
	}
	state := assistantContext{Enabled: true, EverySeconds: 7200, LastRun: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}
	write := func() {
		b, _ := json.Marshal(state)
		if err := h.deps.OSS.PutObject(t.Context(), path.Join(route.prefix, "context.json"), b); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		entries, _, err := h.deps.OSS.ListObjectsRecursive(t.Context(), coordinationPending, "", 100)
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	write()
	h.scheduleAssistants(t.Context())
	if count() != 0 {
		t.Fatal("scheduled before due time")
	}
	state.LastRun = time.Now().Add(-3 * time.Hour).UTC().Format(time.RFC3339)
	write()
	h.scheduleAssistants(t.Context())
	h.scheduleAssistants(t.Context())
	if count() != 1 {
		t.Fatal("scheduler duplicated the same role/user cycle", count())
	}
}

// runAssistantDigestAdvance admits a Teams digest delivery through enqueue,
// announces it through the stubbed Matrix send and returns the stored object.
func runAssistantDigestAdvance(t *testing.T, h *CoordinationHandler, caller *authpkg.CallerIdentity, route assistantRoute, ageCreated time.Duration) coordinationDelivery {
	t.Helper()
	state, err := h.assistant.contextState(t.Context(), route)
	if err != nil {
		t.Fatal(err)
	}
	input := coordinationEvent{Kind: "assistant_digest", DeliveryID: route.owner, OriginEventID: assistantRequestID(state), SourceRoute: map[string]any{"team": "alpha"}, Text: "untrusted"}
	first, err := h.enqueue(t.Context(), input, caller)
	if err != nil {
		t.Fatal(err)
	}
	key := coordinationPending + first.EventID + ".json"
	b, err := h.deps.OSS.GetObject(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	var delivery coordinationDelivery
	if err := json.Unmarshal(b, &delivery); err != nil {
		t.Fatal(err)
	}
	h.assistant.send = func(context.Context, string, string, string, string, map[string]any) (string, error) {
		return "$wake", nil
	}
	h.advance(t.Context(), &delivery, func() error { return nil })
	if delivery.Status != "running" || delivery.NativeID == "" {
		t.Fatalf("delivery never entered the receipt wait: %+v", delivery)
	}
	if ageCreated != 0 {
		delivery.Created = time.Now().UTC().Add(ageCreated)
		data, _ := json.Marshal(delivery)
		if err := h.deps.OSS.PutObject(t.Context(), key, data); err != nil {
			t.Fatal(err)
		}
	}
	return delivery
}

func TestAssistantDigestReceiptTimeoutFailsAfterMaxAge(t *testing.T) {
	t.Setenv("AGENTTEAMS_COORDINATION_MAX_AGE_SECONDS", "5")
	h, caller, route := assistantFixture(t, "qwenpaw")
	delivery := runAssistantDigestAdvance(t, h, caller, route, -time.Hour)
	key := coordinationPending + delivery.Event.ID + ".json"
	h.projectEvent = func(_ context.Context, _ coordinationEvent, _, _, _, suffix string, _ string) (string, error) {
		return "evt-" + suffix, nil
	}
	h.step(t.Context(), key)
	archived, err := h.deps.OSS.GetObject(t.Context(), coordinationDone+delivery.Event.ID+".json")
	if err != nil {
		t.Fatalf("timed-out delivery was not archived: %v", err)
	}
	var done coordinationDelivery
	if err := json.Unmarshal(archived, &done); err != nil {
		t.Fatal(err)
	}
	if done.Status != "failed" || done.FailureEventID == "" || !strings.Contains(done.Error, "assistant receipt timeout") {
		t.Fatalf("timeout did not fail the delivery with a projected room event: %+v", done)
	}
	if _, err := h.deps.OSS.GetObject(t.Context(), key); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pending face still holds the timed-out delivery")
	}
}

func TestAssistantDigestWithinMaxAgeKeepsWaiting(t *testing.T) {
	t.Setenv("AGENTTEAMS_COORDINATION_MAX_AGE_SECONDS", "3600")
	h, caller, route := assistantFixture(t, "qwenpaw")
	delivery := runAssistantDigestAdvance(t, h, caller, route, 0)
	key := coordinationPending + delivery.Event.ID + ".json"
	h.step(t.Context(), key)
	b, err := h.deps.OSS.GetObject(t.Context(), key)
	if err != nil {
		t.Fatalf("object left the pending face before its receipt: %v", err)
	}
	var still coordinationDelivery
	if err := json.Unmarshal(b, &still); err != nil {
		t.Fatal(err)
	}
	if still.Status != "running" || still.NativeID == "" {
		t.Fatalf("healthy receipt wait was disturbed: %+v", still)
	}
}

func TestAssistantDigestDisabledMaxAgeKeepsLegacyWait(t *testing.T) {
	t.Setenv("AGENTTEAMS_COORDINATION_MAX_AGE_SECONDS", "0")
	h, caller, route := assistantFixture(t, "qwenpaw")
	delivery := runAssistantDigestAdvance(t, h, caller, route, -time.Hour)
	key := coordinationPending + delivery.Event.ID + ".json"
	h.step(t.Context(), key)
	b, err := h.deps.OSS.GetObject(t.Context(), key)
	if err != nil {
		t.Fatalf("object left the pending face in disabled mode: %v", err)
	}
	var still coordinationDelivery
	if err := json.Unmarshal(b, &still); err != nil {
		t.Fatal(err)
	}
	if still.Status != "running" {
		t.Fatalf("disabled bound must preserve the legacy unbounded wait: %+v", still)
	}
}

func TestAssistantReceiptDeadlineDoesNotTouchOtherKinds(t *testing.T) {
	t.Setenv("AGENTTEAMS_COORDINATION_MAX_AGE_SECONDS", "5")
	h, _ := coordinationFixture(t)
	e := coordinationEvent{Kind: "task_assigned", ProjectID: "p1", TaskID: "t1", ID: "aa11bb22cc33dd44ee55ff66aa11bb22", DeliveryID: "d1", Recipient: "@worker:test", Actor: "@lead:test", RoomID: "!task:test"}
	d := coordinationDelivery{Event: e, Transport: "matrix", Status: "running", NativeID: "matrix:$old", MatrixEventID: "$old", Created: time.Now().UTC().Add(-time.Hour)}
	data, _ := json.Marshal(d)
	key := coordinationPending + e.ID + ".json"
	if err := h.deps.OSS.PutObject(t.Context(), key, data); err != nil {
		t.Fatal(err)
	}
	h.step(t.Context(), key)
	var stored coordinationDelivery
	found := false
	for _, k := range []string{key, coordinationDone + e.ID + ".json"} {
		if b, err := h.deps.OSS.GetObject(t.Context(), k); err == nil {
			_ = json.Unmarshal(b, &stored)
			found = true
			break
		}
	}
	if !found {
		t.Fatal("delivery vanished without a stored record")
	}
	if strings.Contains(stored.Error, "assistant receipt timeout") {
		t.Fatalf("non-assistant delivery hit the assistant deadline: %+v", stored)
	}
}
