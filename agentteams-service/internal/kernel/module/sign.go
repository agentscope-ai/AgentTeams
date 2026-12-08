package module

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrSignature marks a missing or invalid bundle signature.
var ErrSignature = errors.New("module: invalid bundle signature")

// GenerateKeypair returns a fresh ed25519 keypair.
func GenerateKeypair() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	return ed25519.GenerateKey(rand.Reader)
}

// WriteKeypair stores base64 keys under dir (ed25519.priv, ed25519.pub).
func WriteKeypair(dir string, pub ed25519.PublicKey, priv ed25519.PrivateKey) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "ed25519.pub"), []byte(base64.StdEncoding.EncodeToString(pub)+"\n"), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "ed25519.priv"), []byte(base64.StdEncoding.EncodeToString(priv.Seed())+"\n"), 0o600)
}

// LoadPublicKey reads a base64 ed25519 public key.
func LoadPublicKey(path string) (ed25519.PublicKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("module: invalid public key %s", path)
	}
	return ed25519.PublicKey(b), nil
}

// LoadPrivateKey reads a base64 ed25519 seed.
func LoadPrivateKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(b) != ed25519.SeedSize {
		return nil, fmt.Errorf("module: invalid private key %s", path)
	}
	return ed25519.NewKeyFromSeed(b), nil
}

// SignManifest signs the raw manifest bytes.
func SignManifest(priv ed25519.PrivateKey, raw []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
}

// VerifyManifestSignature verifies sig over the raw manifest bytes.
func VerifyManifestSignature(pub ed25519.PublicKey, raw []byte, sig string) error {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sig))
	if err != nil || len(b) != ed25519.SignatureSize {
		return ErrSignature
	}
	if !ed25519.Verify(pub, raw, b) {
		return ErrSignature
	}
	return nil
}
