package grants

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestDurableScopedCAS(t *testing.T) {
	dir := t.TempDir()
	store := NewFile(dir)
	ctx := context.Background()
	sub := Worker("uid-1")
	rel := CredentialSend(sub, "TOKEN", "x.example")
	initial, err := store.List(ctx, sub)
	if err != nil || len(initial.Grants) != 0 {
		t.Fatal("initial snapshot")
	}
	if err := store.Set(ctx, rel, "@admin:test", initial.Version, true); err != nil {
		t.Fatal(err)
	}
	if err := store.Set(ctx, rel, "@admin:test", initial.Version, false); !errors.Is(err, ErrConflict) {
		t.Fatal("stale grant")
	}
	other := NewFile(dir)
	info, err := os.Stat(other.path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("file permissions")
	}
	s, err := other.List(ctx, sub)
	if err != nil || len(s.Grants) != 1 || s.Grants[0].Relation != rel || s.Grants[0].GrantedBy != "@admin:test" {
		t.Fatal("restart")
	}
	if s2, err := other.List(ctx, Ref{"worker", "uid-2"}); err != nil || len(s2.Grants) != 0 {
		t.Fatal("cross-subject grant")
	}
	mcp := MCPInvoke(sub, "server-1", "worker-example")
	if err := store.Set(ctx, mcp, "@owner:test", s.Version, true); err != nil {
		t.Fatal(err)
	}
	s, _ = store.List(ctx, sub)
	if err := store.Set(ctx, rel, "@admin:test", s.Version, false); err != nil {
		t.Fatal(err)
	}
	s, _ = store.List(ctx, sub)
	if !s.Allows(mcp) || s.Allows(rel) || len(s.Grants) != 1 || s.Grants[0].Relation != mcp {
		t.Fatal("revoke damaged independent relation")
	}
	if err := os.WriteFile(store.path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.List(ctx, sub); err == nil {
		t.Fatal("ignored corrupt data")
	}
	if err := store.Set(ctx, rel, "@admin:test", s.Version, true); err == nil {
		t.Fatal("overwrote corrupt data")
	}
}
