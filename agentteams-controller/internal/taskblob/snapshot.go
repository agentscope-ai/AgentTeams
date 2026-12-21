// Package taskblob provides bounded, replayable task file snapshots.
package taskblob

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
)

const SampleBytes = 256 << 10

var ErrTooLarge = errors.New("task file exceeds size limit")

// Snapshot keeps the prefix needed for sensitivity checks in memory. Larger
// files are privately spooled so every retry sends the same verified bytes.
type Snapshot struct {
	Sample        []byte
	Size          int64
	Digest        string
	file          *os.File
	removeOnClose bool
}

func Capture(src io.Reader, limit int64) (*Snapshot, error) {
	if limit < 0 || limit > MaxSinglePut {
		return nil, ErrTooLarge
	}
	prefix, err := io.ReadAll(io.LimitReader(src, min(limit, SampleBytes)+1))
	if err != nil {
		return nil, err
	}
	if int64(len(prefix)) > limit {
		return nil, ErrTooLarge
	}
	s := &Snapshot{Sample: prefix, Size: int64(len(prefix))}
	h := sha256.New()
	if len(prefix) <= SampleBytes {
		h.Write(prefix)
	} else {
		f, err := os.CreateTemp("", "agt-task-blob-*")
		if err != nil {
			return nil, err
		}
		s.file = f
		// On Unix the descriptor remains usable after unlink, even if a tool
		// timeout kills the process before its deferred cleanup can run.
		s.removeOnClose = os.Remove(f.Name()) != nil
		s.Sample = prefix[:SampleBytes]
		s.Size, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(io.MultiReader(bytes.NewReader(prefix), src), limit+1))
		if err == nil && s.Size > limit {
			err = ErrTooLarge
		}
		if err != nil {
			s.Close()
			return nil, err
		}
	}
	s.Digest = hex.EncodeToString(h.Sum(nil))
	return s, nil
}

func (s *Snapshot) Reader() *io.SectionReader {
	if s.file != nil {
		return io.NewSectionReader(s.file, 0, s.Size)
	}
	return io.NewSectionReader(bytes.NewReader(s.Sample), 0, s.Size)
}

func (s *Snapshot) Close() {
	if s.file != nil {
		_ = s.file.Close()
		if s.removeOnClose {
			_ = os.Remove(s.file.Name())
		}
	}
}
