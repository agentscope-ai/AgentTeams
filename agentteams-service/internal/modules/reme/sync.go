package reme

// Workspace → object-store sync (doc 10 §7).
//
// The per-agent ReMe workspace lives on the service container's durable
// volume (/data/reme/<agent>); the KB agent indexer reads the shared object
// store under agents/<owner>/memory/** and agents/<owner>/digest/**. This
// syncer mirrors the markdown of memory/ and digest/ into that object store,
// so the KB agent scope can be indexed without depending on the ReMe process
// being alive. Runtime-local state (metadata/, session/, mem_session/,
// resource/, logs/) is never uploaded.

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// WorkspaceObject is the remote-object projection the syncer compares
// against. The ETag of a single-PUT S3 object is the content MD5.
type WorkspaceObject struct {
	Key  string
	ETag string
}

// WorkspaceObjectStore is the object-storage seam the syncer writes into.
type WorkspaceObjectStore interface {
	ListObjects(ctx context.Context, prefix string) ([]WorkspaceObject, error)
	GetObject(ctx context.Context, key string) ([]byte, error)
	PutObject(ctx context.Context, key string, content []byte) error
}

// WorkspaceSyncer pushes each agent's memory/ + digest/ markdown into the
// shared object store (one incremental pass per call).
type WorkspaceSyncer struct {
	Store   Store
	Objects WorkspaceObjectStore
	// KeyPrefix is prepended to every object key (the knowledge storage
	// prefix: AGENTTEAMS_SERVICE_KNOWLEDGE_STORAGE_PREFIX).
	KeyPrefix string
	Log       *slog.Logger
}

// NewWorkspaceSyncer builds a syncer; log may be nil.
func NewWorkspaceSyncer(store Store, objects WorkspaceObjectStore, keyPrefix string, log *slog.Logger) *WorkspaceSyncer {
	if log == nil {
		log = slog.Default()
	}
	return &WorkspaceSyncer{Store: store, Objects: objects, KeyPrefix: keyPrefix, Log: log}
}

// SyncOnce runs one push round over every running/reclaimed agent with a
// workspace. It returns the number of objects uploaded. A per-agent failure
// is logged and does not stop the other agents; a store List failure is
// returned.
func (s *WorkspaceSyncer) SyncOnce(ctx context.Context) (int, error) {
	if s.Store == nil || s.Objects == nil {
		return 0, errors.New("reme: workspace sync not configured")
	}
	rows, err := s.Store.List(ctx)
	if err != nil {
		return 0, err
	}
	uploaded := 0
	for _, cfg := range rows {
		if cfg.Status != StatusRunning && cfg.Status != StatusReclaimed {
			continue
		}
		n, err := s.syncAgent(ctx, cfg)
		if err != nil {
			s.Log.Warn("reme: workspace sync failed", "agent", cfg.AgentID, "error", err)
			continue
		}
		uploaded += n
		if n > 0 {
			if err := s.Store.BumpGeneration(ctx, cfg.AgentID); err != nil {
				s.Log.Warn("reme: workspace sync generation update failed", "agent", cfg.AgentID, "error", err)
			}
		}
	}
	return uploaded, nil
}

func (s *WorkspaceSyncer) syncAgent(ctx context.Context, cfg *AgentConfig) (int, error) {
	ws := strings.TrimSpace(cfg.WorkspaceDir)
	if ws == "" {
		return 0, errors.New("empty workspace dir")
	}
	local := map[string][]byte{}
	for _, dir := range []string{"memory", "digest"} {
		root := filepath.Join(ws, dir)
		if _, err := os.Stat(root); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return 0, err
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				return nil
			}
			rel, err := filepath.Rel(ws, path)
			if err != nil {
				return err
			}
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			local[filepath.ToSlash(rel)] = content
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	if len(local) == 0 {
		return 0, nil
	}
	agentPrefix := s.KeyPrefix + "agents/" + cfg.AgentID + "/"
	objects, err := s.Objects.ListObjects(ctx, agentPrefix)
	if err != nil {
		return 0, fmt.Errorf("list remote: %w", err)
	}
	remote := make(map[string]string, len(objects))
	for _, o := range objects {
		remote[o.Key] = strings.Trim(o.ETag, `"`)
	}
	uploaded := 0
	for rel, content := range local {
		key := agentPrefix + rel
		sum := md5.Sum(content)
		if remote[key] == hex.EncodeToString(sum[:]) {
			continue
		}
		if err := s.Objects.PutObject(ctx, key, content); err != nil {
			return uploaded, fmt.Errorf("put %s: %w", key, err)
		}
		uploaded++
	}
	if uploaded > 0 {
		s.Log.Info("reme: workspace synced", "agent", cfg.AgentID, "uploaded", uploaded)
	}
	return uploaded, nil
}

// Hydrate restores an EMPTY local workspace from the object store (doc 10 §7
// pull): memory/ + digest/ markdown is downloaded only when the local
// workspace holds no markdown at all. Existing local content always wins — a
// pull must never overwrite a running agent's workspace. When objects were
// restored, the pulled generation (the row's s3_generation) is recorded in
// s3_pull_gen.
func (s *WorkspaceSyncer) Hydrate(ctx context.Context, cfg *AgentConfig) (int, error) {
	if s.Objects == nil {
		return 0, errors.New("reme: workspace hydration not configured")
	}
	ws := strings.TrimSpace(cfg.WorkspaceDir)
	if ws == "" {
		return 0, errors.New("empty workspace dir")
	}
	if hasLocalAgentMarkdown(ws) {
		return 0, nil
	}
	agentPrefix := s.KeyPrefix + "agents/" + cfg.AgentID + "/"
	objects, err := s.Objects.ListObjects(ctx, agentPrefix)
	if err != nil {
		return 0, fmt.Errorf("list remote: %w", err)
	}
	root := filepath.Clean(ws)
	restored := 0
	for _, o := range objects {
		rel, ok := strings.CutPrefix(o.Key, agentPrefix)
		if !ok || !isAgentMarkdownPath(rel) {
			continue
		}
		dest := filepath.Join(root, filepath.FromSlash(rel))
		// Defense in depth: keys come from object storage; never write outside
		// the workspace.
		if !strings.HasPrefix(dest, root+string(os.PathSeparator)) {
			continue
		}
		content, err := s.Objects.GetObject(ctx, o.Key)
		if err != nil {
			return restored, fmt.Errorf("get %s: %w", o.Key, err)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return restored, err
		}
		if err := os.WriteFile(dest, content, 0o644); err != nil {
			return restored, err
		}
		restored++
	}
	if restored > 0 && s.Store != nil {
		if err := s.Store.SetPullGeneration(ctx, cfg.AgentID, cfg.S3Generation); err != nil {
			s.Log.Warn("reme: workspace hydration generation update failed", "agent", cfg.AgentID, "error", err)
		}
	}
	return restored, nil
}

// isAgentMarkdownPath reports whether an object-store-relative path is one of
// the KB-visible agent memory files: memory/ or digest/ markdown.
func isAgentMarkdownPath(rel string) bool {
	if !strings.HasSuffix(strings.ToLower(rel), ".md") {
		return false
	}
	return strings.HasPrefix(rel, "memory/") || strings.HasPrefix(rel, "digest/")
}

// hasLocalAgentMarkdown reports whether the workspace already holds any
// memory/digest markdown (in which case hydration must not overwrite it).
func hasLocalAgentMarkdown(ws string) bool {
	for _, dir := range []string{"memory", "digest"} {
		found := false
		_ = filepath.WalkDir(filepath.Join(ws, dir), func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !d.IsDir() && strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				found = true
				return fs.SkipAll
			}
			return nil
		})
		if found {
			return true
		}
	}
	return false
}
