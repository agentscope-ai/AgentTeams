// Package grants stores positive authorization relationships. One-shot
// decisions and credentials themselves never enter this store.
package grants

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type Ref struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type Relation struct {
	Subject  Ref    `json:"subject"`
	Action   string `json:"action"`
	Resource Ref    `json:"resource"`
	Target   Ref    `json:"target"`
}

type Grant struct {
	Relation
	GrantedBy string    `json:"grantedBy"`
	GrantedAt time.Time `json:"grantedAt"`
}

type Snapshot struct {
	Version string  `json:"version"`
	Grants  []Grant `json:"grants"`
}

// Allows requires an exact match on every dimension. A grant for one
// action never implies a different action on the same resource.
func (s Snapshot) Allows(want Relation) bool {
	return slices.ContainsFunc(s.Grants, func(g Grant) bool {
		return g.Relation == want && g.GrantedBy != "" && !g.GrantedAt.IsZero()
	})
}

type Store interface {
	List(context.Context, Ref) (Snapshot, error)
	Set(ctx context.Context, relation Relation, actor, expectedVersion string, allow bool) error
}

var ErrConflict = errors.New("authorization version changed")

// File is the single-writer embedded adapter. Re-read on each decision so
// removal is effective immediately and corrupt data cannot widen access.
type File struct {
	mu   sync.Mutex
	path string
}

func NewFile(dir string) *File {
	return &File{path: filepath.Join(dir, "authorization", "grants.json")}
}

type document struct {
	Schema int `json:"schema"`
	Snapshot
}

func (f *File) read() (document, error) {
	var d document
	file, err := os.Open(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return document{1, Snapshot{Version: "empty"}}, nil
	}
	if err != nil {
		return d, err
	}
	defer file.Close()
	return decodeDocument(file)
}

func decodeDocument(file io.Reader) (document, error) {
	var d document
	dec := json.NewDecoder(file)
	dec.DisallowUnknownFields()
	if dec.Decode(&d) != nil || dec.Decode(new(any)) != io.EOF || d.Schema != 1 || d.Version == "" {
		return document{}, errors.New("invalid authorization file")
	}
	return d, nil
}

func (f *File) List(ctx context.Context, sub Ref) (Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	d, err := f.read()
	if err != nil {
		return Snapshot{}, err
	}
	return d.list(sub), nil
}

func (d document) list(sub Ref) Snapshot {
	out := Snapshot{Version: d.Version}
	for _, g := range d.Grants {
		if g.Subject == sub {
			out.Grants = append(out.Grants, g)
		}
	}
	return out
}

func (f *File) Set(ctx context.Context, r Relation, actor, expected string, allow bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.read()
	if err != nil {
		return err
	}
	if err := d.set(r, actor, expected, allow); err != nil {
		return err
	}
	dir := filepath.Dir(f.path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".grants-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	err = enc.Encode(d)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), f.path); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func (d *document) set(r Relation, actor, expected string, allow bool) error {
	if actor == "" || r.Action == "" {
		return errors.New("incomplete permission")
	}
	for _, ref := range []Ref{r.Subject, r.Resource, r.Target} {
		if ref.Kind == "" || ref.ID == "" {
			return errors.New("missing authorization reference")
		}
	}
	if d.Version != expected {
		return ErrConflict
	}
	d.Grants = slices.DeleteFunc(d.Grants, func(g Grant) bool { return g.Relation == r })
	if allow {
		d.Grants = append(d.Grants, Grant{r, actor, time.Now().UTC()})
	}
	d.Version = rand.Text()
	return nil
}
