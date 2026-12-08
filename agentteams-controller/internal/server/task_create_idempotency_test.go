package server

import "testing"

func TestTaskCreateDigestIsStableAndInputSensitive(t *testing.T) {
	base := taskCreateDigest("$src", "@u:server", "!r:server", "leader-1", "Title", "Spec", "proj-1", []string{"$rel"})
	same := taskCreateDigest("$src", "@u:server", "!r:server", "leader-1", "Title", "Spec", "proj-1", []string{"$rel"})
	if base != same {
		t.Fatal("the same inputs must produce the same digest")
	}
	if taskCreateDigest("$src2", "@u:server", "!r:server", "leader-1", "Title", "Spec", "proj-1", []string{"$rel"}) == base {
		t.Fatal("a different source must change the digest")
	}
	if taskCreateDigest("$src", "@u:server", "!r:server", "leader-1", "Title", "Spec", "proj-2", []string{"$rel"}) == base {
		t.Fatal("a different project must change the digest")
	}
	if taskCreateDigest("$src", "@u:server", "!r:server", "leader-1", "Title", "Spec", "proj-1", []string{"$rel", "$rel2"}) == base {
		t.Fatal("a different related-source list must change the digest")
	}
}

func TestIdempotencyKeyPattern(t *testing.T) {
	for _, valid := range []string{"a", "abc-123", "req_1.2:3", "A1._:-"} {
		if !idempotencyKeyPattern.MatchString(valid) {
			t.Fatalf("valid key %q rejected", valid)
		}
	}
	for _, invalid := range []string{"", "has space", "slash/", "new\nline", "x" + string(make([]byte, 200))} {
		if idempotencyKeyPattern.MatchString(invalid) {
			t.Fatalf("invalid key %q accepted", invalid)
		}
	}
}
