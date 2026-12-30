package taskblob

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"
)

func TestPolicy(t *testing.T) {
	for input, want := range map[string]int64{"": 256 << 20, "1GiB": 1 << 30, " 1024 mib ": 1 << 30, "1": 1, "3 Bytes": 3, "5GiB": 5 << 30} {
		p, err := ParsePolicy(input)
		if err != nil || p.MaxBytes != want {
			t.Fatalf("%q: %+v %v", input, p, err)
		}
	}
	for _, input := range []string{"0", "-1", "6GiB", "2GB", "9223372036854775807GiB"} {
		if _, err := ParsePolicy(input); err == nil {
			t.Fatalf("accepted %q", input)
		}
	}
}

func TestCaptureReplaysAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	for _, size := range []int{0, 3, SampleBytes, SampleBytes + 1} {
		original := bytes.Repeat([]byte{42}, size)
		s, err := Capture(bytes.NewReader(original), int64(size))
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			got, err := io.ReadAll(s.Reader())
			if err != nil || !bytes.Equal(got, original) {
				t.Fatal("retry changed file")
			}
		}
		s.Close()
		if _, err := Capture(bytes.NewReader(append(original, 1)), int64(size)); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("limit %d: %v", size, err)
		}
	}
	if items, err := os.ReadDir(dir); err != nil || len(items) > 0 {
		t.Fatalf("temporary files: %v %v", items, err)
	}
}
