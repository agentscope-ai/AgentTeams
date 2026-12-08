package agentconfig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// UserPromptFilename is the only user-editable prompt asset. It is separate
// from runtime.yaml and from the immutable system and collaboration prompts.
const UserPromptFilename = "AGENTS.md"

const MaxUserPromptBytes = 1 << 20

const PromptOriginHeader = "X-AgentTeams-Prompt-Origin"

// PromptOriginRequest carries only the operation facts a trusted Harness relay
// needs to bind to its current turn. The relay supplies all origin identity.
type PromptOriginRequest struct {
	Target        string `json:"target"`
	Method        string `json:"method"`
	ETag          string `json:"etag,omitempty"`
	ContentSHA256 string `json:"contentSha256,omitempty"`
}

var promptAgentName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

var ErrInvalidUserPrompt = errors.New("invalid user prompt")

// UserPrompt is a consistent snapshot of the object, with its storage
// validator (not an independently computed content hash).
type UserPrompt struct {
	Content string `json:"content"`
	ETag    string `json:"etag"`
}

// UserPromptStore is runtime-independent. Callers must authorize the Agent
// identity before using it; arbitrary object paths are never accepted.
type UserPromptStore struct {
	Storage oss.StorageClient
}

func userPromptKey(name string) (string, error) {
	if !promptAgentName.MatchString(name) {
		return "", fmt.Errorf("%w: invalid Agent name", ErrInvalidUserPrompt)
	}
	return "agents/" + name + "/" + UserPromptFilename, nil
}

func validateUserPrompt(content string) error {
	if !utf8.ValidString(content) || len(content) > MaxUserPromptBytes || strings.ContainsRune(content, 0) {
		return fmt.Errorf("%w: expected UTF-8 Markdown up to %d bytes", ErrInvalidUserPrompt, MaxUserPromptBytes)
	}
	return nil
}

// Read binds the body to its observed ETag, so an edit based on this snapshot
// cannot inadvertently replace a change made by another caller.
func (s UserPromptStore) Read(ctx context.Context, name string) (UserPrompt, error) {
	key, err := userPromptKey(name)
	if err != nil {
		return UserPrompt{}, err
	}
	return s.readObject(ctx, key)
}

func (s UserPromptStore) readObject(ctx context.Context, key string) (UserPrompt, error) {
	meta, err := s.Storage.StatMeta(ctx, key)
	if err != nil {
		return UserPrompt{}, err
	}
	if meta.ETag == "" || meta.Size < 0 || meta.Size > MaxUserPromptBytes {
		return UserPrompt{}, fmt.Errorf("%w: unavailable validator or invalid size", ErrInvalidUserPrompt)
	}
	var body []byte
	if meta.Size > 0 {
		reader, ok := s.Storage.(oss.RangeReader)
		if !ok {
			return UserPrompt{}, oss.ErrConditionalUnsupported
		}
		stream, err := reader.OpenRange(ctx, key, 0, meta.Size, meta.ETag)
		if err != nil {
			return UserPrompt{}, err
		}
		defer stream.Close()
		body, err = io.ReadAll(io.LimitReader(stream, MaxUserPromptBytes+1))
		if err != nil {
			return UserPrompt{}, err
		}
	}
	if int64(len(body)) != meta.Size {
		return UserPrompt{}, oss.ErrPreconditionFailed
	}
	if err := validateUserPrompt(string(body)); err != nil {
		return UserPrompt{}, err
	}
	return UserPrompt{Content: string(body), ETag: meta.ETag}, nil
}

// Create seeds a new user prompt only when the object is absent. Reconcile
// and upgrades must never replace an existing prompt with defaults.
func (s UserPromptStore) Create(ctx context.Context, name, content string) error {
	key, err := userPromptKey(name)
	if err != nil {
		return err
	}
	if err := validateUserPrompt(content); err != nil {
		return err
	}
	strict, ok := s.Storage.(interface {
		PutObjectIfNoneMatchStrict(context.Context, string, []byte) error
	})
	if !ok {
		return oss.ErrConditionalUnsupported
	}
	return strict.PutObjectIfNoneMatchStrict(ctx, key, []byte(content))
}

// Replace is a strict conditional write. There is deliberately no blind
// replacement, even on object-storage backends lacking CAS support.
func (s UserPromptStore) Replace(ctx context.Context, name, content, etag string) error {
	key, err := userPromptKey(name)
	if err != nil {
		return err
	}
	if err := validateUserPrompt(content); err != nil {
		return err
	}
	if etag == "" || strings.ContainsAny(etag, "*\"\r\n\x00,") {
		return fmt.Errorf("%w: a concrete ETag is required", ErrInvalidUserPrompt)
	}
	strict, ok := s.Storage.(interface {
		PutObjectIfMatchStrict(context.Context, string, []byte, string) error
	})
	if !ok {
		return oss.ErrConditionalUnsupported
	}
	return strict.PutObjectIfMatchStrict(ctx, key, []byte(content), etag)
}
