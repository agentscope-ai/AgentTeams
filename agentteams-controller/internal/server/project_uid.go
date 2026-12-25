package server

import (
	"crypto/rand"
	"strings"
	"time"
)

// projectULIDCrockford is the Crockford base32 alphabet (no I/L/O/U) used for
// project ids: the same 26-character ULID format the service mints and MFGraph
// accepts as a project_id.
const projectULIDCrockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// newProjectULID returns a 26-character Crockford base32 ULID (48-bit ms
// timestamp + 80 random bits). It mirrors the service NewID generator without
// adding a ULID dependency to the controller.
func newProjectULID() string {
	ms := uint64(time.Now().UnixMilli())
	var b [26]byte
	for i := 9; i >= 0; i-- {
		b[i] = projectULIDCrockford[ms&31]
		ms >>= 5
	}
	var rnd [10]byte
	_, _ = rand.Read(rnd[:])
	for i := 0; i < 16; i++ {
		var v byte
		if i%2 == 0 {
			v = rnd[i/2] >> 5
		} else {
			v = rnd[i/2] & 31
		}
		b[10+i] = projectULIDCrockford[v]
	}
	return string(b[:])
}

// isProjectULID reports whether s is a 26-character Crockford base32 ULID that
// is not all zeros.
func isProjectULID(s string) bool {
	if len(s) != 26 {
		return false
	}
	nonZero := false
	for _, r := range s {
		if !strings.ContainsRune(projectULIDCrockford, r) {
			return false
		}
		if r != '0' {
			nonZero = true
		}
	}
	return nonZero
}
