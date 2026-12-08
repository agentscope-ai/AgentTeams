package resources

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"time"
)

// crockford is the ULID alphabet (Crockford base32, no I/L/O/U).
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewTeamUID returns a 26-character ULID: 48-bit millisecond timestamp plus
// 80 random bits, Crockford-base32 encoded. D35 makes team_uid the immutable
// platform id; the importer generates it when the CR carries no
// agentteams.io/team-id annotation yet.
func NewTeamUID() (string, error) {
	var b [16]byte
	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	if _, err := rand.Read(b[6:]); err != nil {
		return "", fmt.Errorf("resources: generate team_uid: %w", err)
	}
	return encodeULID(b), nil
}

func encodeULID(b [16]byte) string {
	x := new(big.Int).SetBytes(b[:])
	base := big.NewInt(32)
	mod := new(big.Int)
	out := make([]byte, 26)
	for i := 25; i >= 0; i-- {
		x.DivMod(x, base, mod)
		out[i] = crockford[mod.Int64()]
	}
	return string(out)
}

// ValidTeamUID reports whether s looks like a ULID this package generates.
func ValidTeamUID(s string) bool {
	if len(s) != 26 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isCrockford(s[i]) {
			return false
		}
	}
	return true
}

func isCrockford(c byte) bool {
	for i := 0; i < len(crockford); i++ {
		if crockford[i] == c {
			return true
		}
	}
	return false
}
