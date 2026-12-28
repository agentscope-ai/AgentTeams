package server

import (
	"fmt"
	"testing"
	"time"
)

// Benchmarks for the outbox deferral hint (T-63). The durable queue is
// authoritative; these measure only the in-process skip that avoids a
// GetObject for backed-off / leased receipts on each 2 s drain tick.

func BenchmarkOutboxDeferralWaitingHit(b *testing.B) {
	now := time.Now().UTC()
	d := outboxDeferral{}
	d.deferUntil("k", now.Add(time.Hour))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !d.waiting("k", now) {
			b.Fatal("expected waiting")
		}
	}
}

func BenchmarkOutboxDeferralWaitingMiss(b *testing.B) {
	now := time.Now().UTC()
	d := outboxDeferral{}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if d.waiting("absent", now) {
			b.Fatal("expected not waiting")
		}
	}
}

// Distinct keys at cap churn exercises the eviction path.
func BenchmarkOutboxDeferralDeferUntilAtCap(b *testing.B) {
	now := time.Now().UTC()
	d := outboxDeferral{}
	for i := 0; i < maxOutboxDeferrals; i++ {
		d.deferUntil(fmt.Sprintf("k-%d", i), now.Add(time.Hour))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.deferUntil(fmt.Sprintf("k-%d", i%maxOutboxDeferrals), now.Add(time.Hour))
	}
}

func BenchmarkOutboxDeferralPruneLiveAtCap(b *testing.B) {
	now := time.Now().UTC()
	d := outboxDeferral{}
	for j := 0; j < maxOutboxDeferrals; j++ {
		d.deferUntil(fmt.Sprintf("k-%d", j), now.Add(time.Hour))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.prune(now)
	}
}

// One prune over a full cap of expired entries, rebuilt per iteration
// (build cost included; the point is the O(cap) bound, not a micro-optimism).
func BenchmarkOutboxDeferralPruneExpiredAtCap(b *testing.B) {
	now := time.Now().UTC()
	for i := 0; i < b.N; i++ {
		d := outboxDeferral{}
		for j := 0; j < maxOutboxDeferrals; j++ {
			d.deferUntil(fmt.Sprintf("k-%d", j), now.Add(-time.Hour))
		}
		d.prune(now)
	}
}
