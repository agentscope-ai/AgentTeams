package module

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestManifestSignature(t *testing.T) {
	pub, priv, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"module":"pc","version":"1.0.0","files":[]}`)
	sig := SignManifest(priv, raw)
	if err := VerifyManifestSignature(pub, raw, sig); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if err := VerifyManifestSignature(pub, append(raw, byte(10)), sig); !errors.Is(err, ErrSignature) {
		t.Fatalf("tampered manifest error = %v", err)
	}
	if err := VerifyManifestSignature(pub, raw, "bad"); !errors.Is(err, ErrSignature) {
		t.Fatalf("bad sig error = %v", err)
	}
}

func TestManagerRequiresSignature(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	pub, priv, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	dir, manPath := writeTestBundle(t, root, "pc", "1.0.0", map[string]string{"a.txt": "one"})
	m := &Manager{Root: filepath.Join(root, "modules"), TrustedKey: pub}
	if _, err := m.Install(ctx, dir, manPath); !errors.Is(err, ErrSignature) {
		t.Fatalf("unsigned install error = %v", err)
	}
	raw, err := os.ReadFile(manPath)
	if err != nil {
		t.Fatal(err)
	}
	sig := SignManifest(priv, raw)
	if err := os.WriteFile(filepath.Join(dir, "bundle.sig"), []byte(sig), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Install(ctx, dir, manPath); err != nil {
		t.Fatalf("signed install: %v", err)
	}
	otherPub, _, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	m2 := &Manager{Root: filepath.Join(root, "modules2"), TrustedKey: otherPub}
	if _, err := m2.Install(ctx, dir, manPath); !errors.Is(err, ErrSignature) {
		t.Fatalf("wrong key error = %v", err)
	}
}
