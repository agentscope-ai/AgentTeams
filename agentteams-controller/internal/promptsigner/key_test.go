package promptsigner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDeploymentKeyPersistsAndRejectsPublicFile(t *testing.T) {
	dir := t.TempDir()
	private, public, err := LoadOrCreateKey(dir)
	if err != nil || private == "" || public == "" {
		t.Fatalf("create signing key: %v", err)
	}
	persistedPrivate, persistedPublic, err := LoadOrCreateKey(dir)
	if err != nil || persistedPrivate != private || persistedPublic != public {
		t.Fatalf("reload signing key: %v", err)
	}
	if err := os.Chmod(filepath.Join(dir, "prompt-origin-ed25519"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOrCreateKey(dir); err == nil {
		t.Fatal("a readable signing key was accepted")
	}
}
