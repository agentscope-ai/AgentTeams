package backend

import (
	"context"
	"os"
	"strings"
	"testing"
)

// Opt in only with a disposable, offline, signed-out container.
func TestNativeDockerLogin(t *testing.T) {
	name := os.Getenv("AT_TEST_NATIVE_CONTAINER")
	if name == "" {
		t.Skip("requires an isolated test container")
	}
	d := NewDockerBackend(DockerConfig{SocketPath: os.Getenv("AT_TEST_SOCKET"), AntigravityImage: os.Getenv("AT_TEST_IMAGE")}, "")
	ctx := context.Background()
	id := strings.Repeat("a", 32)
	if _, err := d.NativeLogin(ctx, name, "wrong-uid", "start", id, ""); err == nil {
		t.Fatal("wrong volume accepted")
	}
	call := func(action, code string) LoginResult {
		t.Helper()
		r, err := d.NativeLogin(ctx, name, "offline-2043", action, id, code)
		if err != nil {
			t.Fatal(action, err)
		}
		return r
	}
	if call("status", "").Authenticated {
		t.Fatal("expected an empty login volume")
	}
	if !strings.HasPrefix(call("start", "").URL, "https://accounts.google.com/") {
		t.Fatal("missing official login URL")
	}
	call("cancel", "")
	call("start", "")
	if call("submit", "offline-invalid").Authenticated {
		t.Fatal("invalid code accepted")
	}
}
