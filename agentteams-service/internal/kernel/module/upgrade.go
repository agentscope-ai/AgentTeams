package module

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// Upgrader orchestrates the 55 §5 update flow around Manager: install only
// stages bytes; activation takes the global upgrade lease, freezes module
// writes, optionally backs up, runs forward-only migrations, switches the
// version under a health gate, then resumes writes.
type Upgrader struct {
	Manager *Manager
	Lease   func(ctx context.Context) (release func(), err error)
	// StopWrites is called with true before backup/migration and false when
	// the update finishes (success or failure).
	StopWrites func(stop bool)
	// Backup is optional (object-store logical backup); an error aborts
	// before any migration or current-symlink change.
	Backup func(ctx context.Context, module, version string) error
	// Health checks the just-switched version; Manager.Activate rolls the
	// symlink back when it fails.
	Health func(ctx context.Context, module, version string) error
	Log    *slog.Logger
}

// UpdateResult reports one orchestrated update.
type UpdateResult struct {
	Installed bool
	Activated bool
	Module    string
	Version   string
	Path      string
	Migrated  bool
}

// Update installs a bundle and, when activate is true, runs the frozen-window
// activation flow. Installation without activation does not run migrations.
func (u *Upgrader) Update(ctx context.Context, bundleDir, manifestPath string, activate bool) (*UpdateResult, error) {
	if u == nil || u.Manager == nil {
		return nil, fmt.Errorf("module: upgrader is not configured")
	}
	in, err := u.Manager.Install(ctx, bundleDir, manifestPath)
	if err != nil {
		return nil, err
	}
	res := &UpdateResult{Installed: true, Module: in.Module, Version: in.Version, Path: in.Path}
	if !activate {
		return res, nil
	}
	release := func() {}
	if u.Lease != nil {
		r, err := u.Lease(ctx)
		if err != nil {
			return nil, fmt.Errorf("module: acquire upgrade lease: %w", err)
		}
		release = r
	}
	defer release()
	if u.StopWrites != nil {
		u.StopWrites(true)
		defer u.StopWrites(false)
	}
	if u.Backup != nil {
		if err := u.Backup(ctx, in.Module, in.Version); err != nil {
			return nil, fmt.Errorf("module: backup %s %s: %w", in.Module, in.Version, err)
		}
	}
	if err := u.Manager.MigrateVersion(ctx, in.Module, in.Version); err != nil {
		return nil, err
	}
	res.Migrated = true
	var health func(context.Context, string) error
	if u.Health != nil {
		moduleID, version := in.Module, in.Version
		health = func(hctx context.Context, _ string) error { return u.Health(hctx, moduleID, version) }
	}
	if err := u.Manager.Activate(ctx, in.Module, in.Version, health); err != nil {
		return nil, err
	}
	res.Activated = true
	if u.Log != nil {
		u.Log.Info("module updated", "module", in.Module, "version", in.Version)
	}
	return res, nil
}

// NewUpgrader returns an Upgrader bound to m.
func NewUpgrader(m *Manager) *Upgrader { return &Upgrader{Manager: m} }

// UpgradeLeaseTTL is the default lease lifetime for one module activation.
const UpgradeLeaseTTL = 10 * time.Minute
