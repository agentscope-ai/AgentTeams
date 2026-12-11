package server

import (
	"strings"
	"testing"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

func TestCoordinationRecipientIdentity(t *testing.T) {
	cases := []struct {
		name  string
		event coordinationEvent
		want  string
	}{
		{name: "stored recipient name wins", event: coordinationEvent{Recipient: "@old:server", RecipientName: "worker-a"}, want: "worker-a"},
		{name: "legacy matrix localpart", event: coordinationEvent{Recipient: "@worker-a:matrix.local"}, want: "worker-a"},
		{name: "plain worker name is not a Matrix user id", event: coordinationEvent{Recipient: "worker-a"}, want: ""},
		{name: "empty localpart", event: coordinationEvent{Recipient: "@:matrix.local"}, want: ""},
		{name: "missing server part", event: coordinationEvent{Recipient: "@worker-a"}, want: ""},
		{name: "unsafe localpart", event: coordinationEvent{Recipient: "@worker/a:matrix.local"}, want: ""},
		{name: "empty event", event: coordinationEvent{}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := coordinationRecipientIdentity(tc.event); got != tc.want {
				t.Fatalf("coordinationRecipientIdentity() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRecipientIdentityDrifted(t *testing.T) {
	h, _ := coordinationFixture(t)
	// The fixture's worker-cr currently has Status.MatrixUserID = "@worker:test".

	current, drifted := h.recipientIdentityDrifted(t.Context(), coordinationEvent{Recipient: "@worker:old-server", RecipientName: "worker-cr"})
	if !drifted || current != "@worker:test" {
		t.Fatalf("same registered worker with a new server name must drift: %q %v", current, drifted)
	}

	if current, drifted := h.recipientIdentityDrifted(t.Context(), coordinationEvent{Recipient: "@worker:test", RecipientName: "worker-cr"}); drifted {
		t.Fatalf("unchanged id reported as drift: %q", current)
	}

	current, drifted = h.recipientIdentityDrifted(t.Context(), coordinationEvent{Recipient: "@worker-cr:old-server"})
	if !drifted || current != "@worker:test" {
		t.Fatalf("legacy localpart without recipient name must detect drift: %q %v", current, drifted)
	}

	if _, drifted := h.recipientIdentityDrifted(t.Context(), coordinationEvent{Recipient: "@ghost:old-server", RecipientName: "ghost-cr"}); drifted {
		t.Fatal("a recipient without a registered worker is identity drift")
	}

	if _, drifted := h.recipientIdentityDrifted(t.Context(), coordinationEvent{Recipient: "worker-cr"}); drifted {
		t.Fatal("a non-Matrix recipient cannot be identity drift")
	}
}

// TestStaleRecipientDeliveryStopsAndSurfaces is the regression for the
// full-Matrix-recipient-identity change: the localpart stays the same and the
// server name changes. The old delivery must stop as a terminal, surfaced
// failure and must not be replayed onto the new Matrix account.
func TestStaleRecipientDeliveryStopsAndSurfaces(t *testing.T) {
	h, _ := coordinationFixture(t)
	d := coordinationDelivery{
		Status: "queued",
		Event: coordinationEvent{
			Kind:          "handoff",
			ID:            "a1b2c3d4e5f60718293a4b5c6d7e8f90",
			Recipient:     "@worker:old-server",
			RecipientName: "worker-cr",
			OriginEventID: "$orig:test",
			SourceRoute:   map[string]any{"target_session": "!task:test", "target_user": "@manager:test"},
			ActorRole:     string(authpkg.RoleManager),
			ActorName:     "default",
			Team:          "alpha",
		},
	}
	h.advance(t.Context(), &d, func() error { return nil })
	if d.Status != "failed" {
		t.Fatalf("status = %q (error %q), want failed", d.Status, d.Error)
	}
	if d.Event.Recipient != "@worker:old-server" {
		t.Fatalf("delivery rewritten to %q; the old full Matrix user id must stay bound", d.Event.Recipient)
	}
	if !strings.Contains(d.Error, "@worker:old-server") || !strings.Contains(d.Error, "@worker:test") {
		t.Fatalf("failure must name both Matrix user ids: %q", d.Error)
	}
}

func TestRunningAssignmentKeepsItsOriginalMatrixRecipient(t *testing.T) {
	h, _ := coordinationFixture(t)
	d := coordinationDelivery{
		Status:    "running",
		Transport: "matrix",
		NativeID:  "matrix:$assignment",
		Event: coordinationEvent{
			Kind:          "task_assigned",
			ProjectID:     "p1",
			TaskID:        "t1",
			DeliveryID:    "delegate-1",
			Recipient:     "@worker:old-server",
			RecipientName: "worker-cr",
			RecipientKind: "worker",
			ActorRole:     authpkg.RoleTeamLeader,
			ActorName:     "lead-cr",
			Team:          "alpha",
		},
	}
	h.advance(t.Context(), &d, func() error { return nil })
	if d.Status != "failed" || !strings.Contains(d.Error, "Team Leader reassignment") {
		t.Fatalf("running delivery status = %q, error = %q", d.Status, d.Error)
	}
	if d.Event.Recipient != "@worker:old-server" || d.NativeID != "matrix:$assignment" {
		t.Fatalf("running delivery lost its original recipient or execution: %q, %q", d.Event.Recipient, d.NativeID)
	}
}

// TestUnknownRecipientStaysIgnored keeps the legacy outcome for a recipient
// that no registered worker answers to: there is nothing to surface and
// nowhere to reassign.
func TestUnknownRecipientStaysIgnored(t *testing.T) {
	h, _ := coordinationFixture(t)
	d := coordinationDelivery{
		Status: "queued",
		Event: coordinationEvent{
			Kind:          "handoff",
			ID:            "c3d4e5f60718293a4b5c6d7e8f91a2b3",
			Recipient:     "@ghost:old-server",
			RecipientName: "ghost-cr",
			OriginEventID: "$orig:test",
			SourceRoute:   map[string]any{"target_session": "!task:test", "target_user": "@manager:test"},
			ActorRole:     string(authpkg.RoleManager),
			ActorName:     "default",
			Team:          "alpha",
		},
	}
	h.advance(t.Context(), &d, func() error { return nil })
	if d.Status != "ignored" || d.Error != "recipient or execution identity changed" {
		t.Fatalf("status = %q (error %q), want ignored with the legacy error", d.Status, d.Error)
	}
}

// TestFreshDispatchTargetsTheNewAccountDirectly proves the reassignment path:
// a new dispatch enqueued with the Worker's current full Matrix user id
// passes the identity gate untouched, so the new account receives work only
// after an explicit new dispatch (the Team Leader's reassignment).
func TestFreshDispatchTargetsTheNewAccountDirectly(t *testing.T) {
	h, _ := coordinationFixture(t)
	if current, drifted := h.recipientIdentityDrifted(t.Context(), coordinationEvent{Recipient: "@worker:test", RecipientName: "worker-cr"}); drifted {
		t.Fatalf("current id reported as drift: %q", current)
	}
	d := coordinationDelivery{
		Status: "queued",
		Event: coordinationEvent{
			Kind:          "handoff",
			ID:            "b2c3d4e5f60718293a4b5c6d7e8f91a2",
			Recipient:     "@lead:test",
			RecipientName: "lead-cr",
			OriginEventID: "$orig:test",
			SourceRoute:   map[string]any{"target_session": "!task:test", "target_user": "@manager:test"},
			ActorRole:     string(authpkg.RoleManager),
			ActorName:     "default",
			Team:          "alpha",
		},
	}
	h.advance(t.Context(), &d, func() error { return nil })
	// The dispatch must not be stopped or ignored for identity reasons. The
	// synthetic event may still fail later at native admission (no real
	// worker harness in the fixture); that is a transport-side outcome and
	// unrelated to the identity gate.
	if d.Status == "ignored" {
		t.Fatalf("fresh dispatch was identity-ignored: %q", d.Error)
	}
	if strings.Contains(d.Error, "Matrix user identity changed") {
		t.Fatalf("fresh dispatch stopped for identity reasons: %q", d.Error)
	}
	if d.Event.Recipient != "@lead:test" {
		t.Fatalf("fresh dispatch recipient rewritten: %q", d.Event.Recipient)
	}
}
