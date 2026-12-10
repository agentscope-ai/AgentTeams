package promptsigner

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const maxClaimBytes = 4096

// Serve signs claims from exactly the trusted root bridge of this Leader.
// Agent shell processes run with unique unprivileged UIDs and only have their
// own turn relay socket, never the deployment key or this socket.
func Serve(ctx context.Context, socket, keyFile, leader string) error {
	keyBytes, err := os.ReadFile(keyFile)
	if err != nil {
		return err
	}
	key, err := DecodePrivateKey(keyBytes)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(socket), 0700); err != nil {
		return err
	}
	if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket == 0 {
		return errors.New("prompt signer path is occupied by a non-socket")
	}
	if err := os.Remove(socket); err != nil && !os.IsNotExist(err) {
		return err
	}
	srv, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return err
	}
	defer srv.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	for {
		conn, err := srv.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		signClaim(conn, key, leader)
	}
}

func signClaim(conn *net.UnixConn, key ed25519.PrivateKey, leader string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	raw, err := conn.SyscallConn()
	if err != nil {
		return
	}
	var peer *unix.Ucred
	err = raw.Control(func(fd uintptr) { peer, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) })
	if err != nil || peer == nil || peer.Uid != 0 {
		return
	}
	line, err := bufio.NewReaderSize(conn, maxClaimBytes+1).ReadSlice('\n')
	if err != nil || len(line) < 2 || len(line)-1 > maxClaimBytes {
		return
	}
	payload := line[:len(line)-1]
	body, err := base64.RawURLEncoding.DecodeString(string(payload))
	if err != nil {
		return
	}
	var claim struct {
		Leader string `json:"leader"`
		Method string `json:"method"`
		Event  string `json:"sourceEventId"`
	}
	if json.Unmarshal(body, &claim) != nil || claim.Leader != leader ||
		(claim.Method != "GET" && claim.Method != "PUT") || !strings.HasPrefix(claim.Event, "$") {
		return
	}
	signature := base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, payload))
	_, _ = conn.Write([]byte(signature + "\n"))
}
