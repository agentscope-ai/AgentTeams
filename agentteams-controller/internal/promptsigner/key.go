package promptsigner

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"time"
)

// LoadOrCreateKey keeps the deployment's verifier stable across Controller
// restarts. The key only goes to the isolated signer container.
func LoadOrCreateKey(dir string) (string, string, error) {
	name := filepath.Join(dir, "prompt-origin-ed25519")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	info, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			return "", "", err
		}
		temporary, err := os.CreateTemp(dir, ".prompt-origin-")
		if err != nil {
			return "", "", err
		}
		defer os.Remove(temporary.Name())
		_, writeErr := temporary.WriteString(base64.RawURLEncoding.EncodeToString(key))
		if writeErr == nil {
			writeErr = temporary.Sync()
		}
		if err := errors.Join(writeErr, temporary.Close()); err != nil {
			return "", "", err
		}
		if err := os.Link(temporary.Name(), name); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", "", err
		}
	}
	info, err = os.Lstat(name)
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", "", fmt.Errorf("prompt origin key requires a private regular file")
	}
	encoded, err := os.ReadFile(name)
	if err != nil {
		return "", "", err
	}
	private, err := DecodePrivateKey(encoded)
	if err != nil {
		return "", "", err
	}
	return string(encoded), base64.RawURLEncoding.EncodeToString(private.Public().(ed25519.PublicKey)), nil
}

func DecodePrivateKey(encoded []byte) (ed25519.PrivateKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(string(encoded))
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid Ed25519 prompt origin key")
	}
	return ed25519.PrivateKey(raw), nil
}

func Ready(socket string) error {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return err
	}
	return conn.Close()
}
