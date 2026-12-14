package module

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// LockEntry is one modules.lock record (55 §3): id/version/digest/
// manifest hash and the currently active flag.
type LockEntry struct {
	Module       string    `json:"module"`
	Version      string    `json:"version"`
	SHA256       string    `json:"sha256,omitempty"`
	ManifestHash string    `json:"manifest_hash,omitempty"`
	Active       bool      `json:"active"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type lockDoc struct {
	Entries []LockEntry `json:"entries"`
}

func (m *Manager) lockPath() string { return filepath.Join(m.Root, "modules.lock") }

func (m *Manager) readLock() (*lockDoc, error) {
	raw, err := os.ReadFile(m.lockPath())
	if err != nil {
		if os.IsNotExist(err) {
			return &lockDoc{}, nil
		}
		return nil, fmt.Errorf("module: read modules.lock: %w", err)
	}
	var doc lockDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("module: parse modules.lock: %w", err)
	}
	return &doc, nil
}

// Lock returns the modules.lock entries, sorted by module then version.
func (m *Manager) Lock() ([]LockEntry, error) {
	doc, err := m.readLock()
	if err != nil {
		return nil, err
	}
	out := append([]LockEntry(nil), doc.Entries...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Module != out[j].Module {
			return out[i].Module < out[j].Module
		}
		return out[i].Version < out[j].Version
	})
	return out, nil
}

// upsertLock records one module version and, when active, marks it as the
// only active version of that module. Callers hold the manager flock.
func (m *Manager) upsertLock(module, version, sha, manifestHash string, active bool) error {
	if module == "" || version == "" {
		return fmt.Errorf("module: modules.lock: module and version are required")
	}
	if err := os.MkdirAll(m.Root, 0o755); err != nil {
		return fmt.Errorf("module: create root: %w", err)
	}
	doc, err := m.readLock()
	if err != nil {
		return err
	}
	now := m.now()
	found := false
	for i := range doc.Entries {
		e := &doc.Entries[i]
		if e.Module != module {
			continue
		}
		if active {
			e.Active = false
		}
		if e.Version != version {
			continue
		}
		found = true
		if sha != "" {
			e.SHA256 = sha
		}
		if manifestHash != "" {
			e.ManifestHash = manifestHash
		}
		if active {
			e.Active = true
		}
		e.UpdatedAt = now
	}
	if !found {
		doc.Entries = append(doc.Entries, LockEntry{Module: module, Version: version, SHA256: sha, ManifestHash: manifestHash, Active: active, UpdatedAt: now})
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("module: marshal modules.lock: %w", err)
	}
	tmp := m.lockPath() + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o644); err != nil {
		return fmt.Errorf("module: write modules.lock: %w", err)
	}
	if err := os.Rename(tmp, m.lockPath()); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("module: rename modules.lock: %w", err)
	}
	return nil
}
