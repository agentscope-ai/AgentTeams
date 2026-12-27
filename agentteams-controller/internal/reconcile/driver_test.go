package reconcile

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeReconcileServer serves a mutable snapshot and records dispatched intents.
type fakeReconcileServer struct {
	mu       sync.Mutex
	snapshot Snapshot
	intents  []Intent
}

func (f *fakeReconcileServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/v1/reconcile/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer internal-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(f.snapshot)
	})
	mux.HandleFunc("/internal/v1/reconcile/intents", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer internal-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var intent Intent
		if err := json.NewDecoder(r.Body).Decode(&intent); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.intents = append(f.intents, intent)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "enqueued"})
	})
	return mux
}

func (f *fakeReconcileServer) setSnapshot(s Snapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshot = s
}

func (f *fakeReconcileServer) dispatched() []Intent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Intent(nil), f.intents...)
}

func newTestDriver(t *testing.T, f *fakeReconcileServer) (*Driver, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	client := NewClient(srv.URL, "internal-token")
	return NewDriver(client, NewHTTPDispatcher(client), time.Second), srv
}

func TestDriverFirstPollDispatchesAll(t *testing.T) {
	f := &fakeReconcileServer{snapshot: Snapshot{
		Workers: []Entry{{Kind: "Worker", Name: "w1", Generation: 1}},
		Teams:   []Entry{{Kind: "Team", Name: "t1", Generation: 2}},
	}}
	d, _ := newTestDriver(t, f)
	if err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	intents := f.dispatched()
	if len(intents) != 2 {
		t.Fatalf("intents = %v, want 2", intents)
	}
	for _, intent := range intents {
		if intent.Reason != "new" {
			t.Fatalf("intent reason = %q, want new", intent.Reason)
		}
	}
}

func TestDriverSteadyStateDispatchesNothing(t *testing.T) {
	f := &fakeReconcileServer{snapshot: Snapshot{
		Workers: []Entry{{Kind: "Worker", Name: "w1", Generation: 1}},
	}}
	d, _ := newTestDriver(t, f)
	if err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("first PollOnce: %v", err)
	}
	if err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	if got := len(f.dispatched()); got != 1 {
		t.Fatalf("dispatched %d intents, want 1 (steady state must be silent)", got)
	}
}

func TestDriverChangeAndDelete(t *testing.T) {
	f := &fakeReconcileServer{snapshot: Snapshot{
		Workers: []Entry{{Kind: "Worker", Name: "w1", Generation: 1}, {Kind: "Worker", Name: "w2", Generation: 1}},
	}}
	d, _ := newTestDriver(t, f)
	if err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("first PollOnce: %v", err)
	}
	f.setSnapshot(Snapshot{
		Workers: []Entry{{Kind: "Worker", Name: "w1", Generation: 3}},
	})
	if err := d.PollOnce(context.Background()); err != nil {
		t.Fatalf("second PollOnce: %v", err)
	}
	intents := f.dispatched()
	if len(intents) != 4 {
		t.Fatalf("intents = %v, want 4", intents)
	}
	changed, deleted := 0, 0
	for _, intent := range intents[2:] {
		switch intent.Reason {
		case "changed":
			changed++
			if intent.Name != "w1" || intent.Generation != 3 {
				t.Fatalf("changed intent = %+v", intent)
			}
		case "deleted":
			deleted++
			if intent.Name != "w2" {
				t.Fatalf("deleted intent = %+v", intent)
			}
		}
	}
	if changed != 1 || deleted != 1 {
		t.Fatalf("changed=%d deleted=%d, want 1/1", changed, deleted)
	}
}

func TestDriverUnconfiguredFailsClosed(t *testing.T) {
	d := NewDriver(NewClient("", ""), NewHTTPDispatcher(NewClient("", "")), time.Second)
	if err := d.PollOnce(context.Background()); err == nil {
		t.Fatal("unconfigured driver poll succeeded")
	}
}
