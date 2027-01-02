package taskblob

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	DefaultMaxBytes int64 = 256 << 20
	// Preserve the buffered transfer threshold and the pre-policy Controller fallback.
	LegacyMaxBytes int64 = 64 << 20
	// Immutable artifacts use a single conditional PUT. Multipart completion
	// cannot provide the same create-if-absent guarantee on all backends.
	MaxSinglePut int64 = 5 << 30
)

type Policy struct {
	MaxBytes int64 `json:"maxBytes"`
}

func ParsePolicy(value string) (Policy, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return Policy{DefaultMaxBytes}, nil
	}
	scale := int64(1)
	for _, unit := range []struct {
		suffix string
		factor int64
	}{
		{"gib", 1 << 30}, {"mib", 1 << 20}, {"bytes", 1}, {"b", 1},
	} {
		if strings.HasSuffix(strings.ToLower(value), unit.suffix) {
			scale = unit.factor
			value = strings.TrimSpace(value[:len(value)-len(unit.suffix)])
			break
		}
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 1 || n > MaxSinglePut/scale {
		return Policy{}, fmt.Errorf("AGENTTEAMS_FILE_MAX_SIZE must be a positive integer in bytes, MiB or GiB up to 5 GiB")
	}
	return Policy{n * scale}, nil
}
