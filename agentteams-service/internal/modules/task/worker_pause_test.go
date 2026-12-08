package task

import (
	"context"
	"reflect"
	"testing"
)

// During a module activation the global upgrade lease is held; the scanner and
// the scheduler must return before touching the store (A3 freeze).
func TestScannerPausedSkipsScan(t *testing.T) {
	called := false
	sc := &Scanner{Paused: func(context.Context) bool { called = true; return true }}
	stats, err := sc.ScanOnce(context.Background())
	if err != nil {
		t.Fatalf("paused scan err = %v", err)
	}
	if !called {
		t.Fatal("paused probe was not consulted")
	}
	if !reflect.DeepEqual(stats, ScanStats{}) {
		t.Fatalf("paused scan did work: %#v", stats)
	}
}

func TestSchedulerPausedSkipsTick(t *testing.T) {
	called := false
	s := &Scheduler{Paused: func(context.Context) bool { called = true; return true }}
	stats, err := s.Tick(context.Background())
	if err != nil {
		t.Fatalf("paused tick err = %v", err)
	}
	if !called {
		t.Fatal("paused probe was not consulted")
	}
	if !reflect.DeepEqual(stats, SchedulerStats{}) {
		t.Fatalf("paused tick did work: %#v", stats)
	}
}
