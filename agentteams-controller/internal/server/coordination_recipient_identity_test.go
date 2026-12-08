package server

import "testing"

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

func TestCoordinationRetryRecipientUsesCanonicalName(t *testing.T) {
	queued := coordinationEvent{Recipient: "@worker-a-old:matrix.local"}
	retry, ok := coordinationRetryRecipient(queued)
	if !ok || retry.Recipient != "worker-a-old" {
		t.Fatalf("retry = %+v ok=%v, want recipient worker-a-old", retry, ok)
	}
	if queued.Recipient != "@worker-a-old:matrix.local" {
		t.Fatalf("retry must not mutate the queued event: %+v", queued)
	}
	stored := coordinationEvent{Recipient: "@worker-a-old:matrix.local", RecipientName: "worker-a"}
	if retry, ok := coordinationRetryRecipient(stored); !ok || retry.Recipient != "worker-a" {
		t.Fatalf("stored-name retry = %+v ok=%v", retry, ok)
	}
	if _, ok := coordinationRetryRecipient(coordinationEvent{Recipient: "worker-a"}); ok {
		t.Fatal("non-matrix recipient must not be retried")
	}
}

func TestCoordinationAcceptRecoveredRecipient(t *testing.T) {
	queued := coordinationEvent{Recipient: "@worker-a-old:matrix.local", RecipientName: "worker-a"}
	refreshed := coordinationEvent{Recipient: "@worker-a-new:matrix.local", RecipientName: "worker-a"}
	if !coordinationAcceptRecoveredRecipient(queued, refreshed) {
		t.Fatal("same registered worker with a refreshed Matrix user id must be accepted")
	}
	different := coordinationEvent{Recipient: "@worker-b-new:matrix.local", RecipientName: "worker-b"}
	if coordinationAcceptRecoveredRecipient(queued, different) {
		t.Fatal("a genuinely different recipient must stay rejected")
	}
	legacy, ok := coordinationRetryRecipient(coordinationEvent{Recipient: "@worker-a-old:matrix.local"})
	if !ok || !coordinationAcceptRecoveredRecipient(coordinationEvent{Recipient: "@worker-a-old:matrix.local"}, coordinationEvent{Recipient: "@worker-a-new:matrix.local", RecipientName: legacy.Recipient}) {
		t.Fatal("legacy events without recipient_name must recover via the Matrix localpart")
	}
}
