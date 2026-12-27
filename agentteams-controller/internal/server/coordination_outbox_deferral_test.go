package server

import (
	"testing"
	"time"
)

func TestOutboxDeferralWaitsUntilDeadline(t *testing.T) {
	now := time.Now().UTC()
	var d outboxDeferral
	if d.waiting("k", now) {
		t.Fatal("empty deferral must not wait")
	}
	d.deferUntil("k", now.Add(time.Minute))
	if !d.waiting("k", now.Add(30*time.Second)) {
		t.Fatal("deferred key must wait before its deadline")
	}
	if d.waiting("k", now.Add(time.Minute)) {
		t.Fatal("deferred key must be read once the deadline is reached")
	}
}

func TestOutboxDeferralPrunesExpired(t *testing.T) {
	now := time.Now().UTC()
	d := outboxDeferral{}
	d.deferUntil("expired", now.Add(time.Second))
	d.deferUntil("live", now.Add(time.Hour))
	d.prune(now.Add(2 * time.Second))
	if !d.waiting("live", now) {
		t.Fatal("live entry was pruned")
	}
	if _, ok := d.until["expired"]; ok {
		t.Fatal("expired entry survived prune")
	}
}
