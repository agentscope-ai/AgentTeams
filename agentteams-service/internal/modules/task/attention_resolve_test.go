package task

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// POST /tasks/{id}/attention/resolve validation: every rejection happens
// before the transaction, so a zero Store (nil DB) proves the ordering.
func TestResolveAttentionValidationBeforeWrites(t *testing.T) {
	store := &Store{}
	ctx := context.Background()
	human := Actor{Type: "human", ID: "alice"}

	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{}, human); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("empty resolution: err=%v, want ErrInvalidRequest", err)
	}
	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{Resolution: strings.Repeat("x", 501)}, human); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("501-char resolution: err=%v, want ErrInvalidRequest", err)
	}
	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{Resolution: "a", Comment: strings.Repeat("字", 501)}, human); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("501-char comment: err=%v, want ErrInvalidRequest", err)
	}
	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{Resolution: "a", Evidence: json.RawMessage(strings.Repeat("x", 4097))}, human); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("5KB evidence: err=%v, want ErrInvalidRequest", err)
	}
	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{Resolution: "a", Evidence: json.RawMessage("[]")}, human); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("non-object evidence: err=%v, want ErrInvalidRequest", err)
	}
	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{Resolution: "a", ResolvedVia: "telepathy"}, human); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid resolved_via: err=%v, want ErrInvalidRequest", err)
	}
	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{Resolution: "a", Kind: "nonsense"}, human); !errors.Is(err, ErrAttentionKindInvalid) {
		t.Fatalf("invalid kind: err=%v, want ErrAttentionKindInvalid", err)
	}
	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{Resolution: "a"}, Actor{Type: "worker", ID: "w1"}); !errors.Is(err, ErrAttentionResolveRequiresHuman) {
		t.Fatalf("worker caller: err=%v, want ErrAttentionResolveRequiresHuman", err)
	}
	// Privileged human (Human CR permissionLevel 1): the controller issues
	// Type=="system" for its RoleAdmin mapping, but the signed Human
	// attestation must pass the gate. An empty resolution proves the call
	// got PAST the gate into validation.
	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{}, Actor{Type: "system", ID: "stg-admin", Human: true}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("system+human caller: err=%v, want ErrInvalidRequest (past the human gate)", err)
	}
	if _, err := store.ResolveAttention(ctx, "t1", ResolveAttentionRequest{Resolution: "a"}, Actor{Type: "system", ID: "admin"}); !errors.Is(err, ErrAttentionResolveRequiresHuman) {
		t.Fatalf("system caller: err=%v, want ErrAttentionResolveRequiresHuman", err)
	}
}

func TestAttentionHasOption(t *testing.T) {
	record := &AttentionRecord{Options: []AttentionOption{{ID: "a"}, {ID: "b"}}}
	if !attentionHasOption(record, "a") || attentionHasOption(record, "c") {
		t.Fatalf("option matching is wrong: %+v", record.Options)
	}
	if attentionHasOption(&AttentionRecord{}, "a") {
		t.Fatal("record without options accepted an option id")
	}
}
