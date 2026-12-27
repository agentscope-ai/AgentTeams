package server

import (
	"fmt"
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

// The hint map must stay bounded even if more receipts are backed off at
// once than the cap, and evicting a hint must not lose a live deadline
// for a key that is re-deferred.
func TestOutboxDeferralCapEvictsWithoutLosingLiveKey(t *testing.T) {
	now := time.Now().UTC()
	d := outboxDeferral{}
	for i := 0; i < maxOutboxDeferrals+100; i++ {
		d.deferUntil(fmt.Sprintf("k-%d", i), now.Add(time.Hour))
	}
	if len(d.until) > maxOutboxDeferrals {
		t.Fatalf("deferral map grew past cap: %d > %d", len(d.until), maxOutboxDeferrals)
	}
	d.deferUntil("live", now.Add(time.Hour))
	if !d.waiting("live", now) {
		t.Fatal("re-deferred key must wait")
	}
	if len(d.until) > maxOutboxDeferrals {
		t.Fatalf("deferral map grew past cap on update: %d", len(d.until))
	}
}

func TestOutboxDeferralUpdateInPlaceDoesNotGrow(t *testing.T) {
	now := time.Now().UTC()
	d := outboxDeferral{}
	for i := 0; i < maxOutboxDeferrals; i++ {
		d.deferUntil(fmt.Sprintf("k-%d", i), now.Add(time.Hour))
	}
	for i := 0; i < maxOutboxDeferrals; i++ {
		d.deferUntil(fmt.Sprintf("k-%d", i), now.Add(2*time.Hour))
	}
	if len(d.until) != maxOutboxDeferrals {
		t.Fatalf("updates to existing keys changed size: %d", len(d.until))
	}
}
