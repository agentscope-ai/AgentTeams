package module

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// KernelVersion is the protocol-compatible kernel version used when a
// manifest declares requires[agentteams-service]. It can be overridden on
// Manager for build-time versioning.
const KernelVersion = "0.1.0"

// CheckPlatform rejects a bundle whose platforms list does not contain the
// running GOOS/GOARCH (empty list = architecture-agnostic).
func (m *BundleManifest) CheckPlatform(goos, goarch string) error {
	if len(m.Platforms) == 0 {
		return nil
	}
	want := goos + "/" + goarch
	for _, p := range m.Platforms {
		if p == want {
			return nil
		}
	}
	return fmt.Errorf("%w: module %s does not support platform %s", ErrInvalidBundle, m.Module, want)
}

// CheckRequires enforces requires[agentteams-service] against kernelVersion.
func CheckRequires(requires map[string]string, kernelVersion string) error {
	expr, ok := requires["agentteams-service"]
	if !ok || strings.TrimSpace(expr) == "" {
		return nil
	}
	ok, err := constraintSatisfied(expr, kernelVersion)
	if err != nil {
		return fmt.Errorf("%w: requires.agentteams-service %q: %v", ErrInvalidBundle, expr, err)
	}
	if !ok {
		return fmt.Errorf("%w: kernel %s does not satisfy requires.agentteams-service %q", ErrInvalidBundle, kernelVersion, expr)
	}
	return nil
}

// CheckChannel enforces the alpha/beta/stable channel allowlist.
func (m *BundleManifest) CheckChannel(allowed []string) error {
	if len(allowed) == 0 {
		return nil
	}
	ch := strings.TrimSpace(m.Channel)
	for _, a := range allowed {
		if ch == strings.TrimSpace(a) {
			return nil
		}
	}
	return fmt.Errorf("%w: module %s channel %q is not allowed (allowed: %s)", ErrInvalidBundle, m.Module, ch, strings.Join(allowed, ","))
}

// RunMigrations executes the manifest migration command inside dir. It runs
// once per installed version; the caller holds the manager lock.
//
// env carries the deployment values the module's migrate subcommand needs
// (for mfgraph: MFGRAPH_DSN plus MODULE_ID); it is appended to the inherited
// process environment so PATH/HOME keep working. The values may contain DSNs
// or tokens and are never logged; only the command output is echoed on
// failure (an absent variable is reported by name by the module itself).
func (m *BundleManifest) RunMigrations(ctx context.Context, dir string, env []string) error {
	if m.Migrations == nil || len(m.Migrations.Command) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.Migrations.Command[0], m.Migrations.Command[1:]...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("module: migrations for %s %s: %w: %s", m.Module, m.Version, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// constraintSatisfied evaluates a simple space/comma separated semver range
// (>=, <=, >, <, =, ==). Pre-release/build suffixes are ignored.
func constraintSatisfied(expr, version string) (bool, error) {
	target, err := parseSemver(version)
	if err != nil {
		return false, fmt.Errorf("kernel version: %w", err)
	}
	parts := strings.FieldsFunc(expr, func(r rune) bool { return r == ',' || r == ' ' })
	if len(parts) == 0 {
		return false, fmt.Errorf("empty constraint")
	}
	for _, raw := range parts {
		op := "="
		v := raw
		for _, prefix := range []string{">=", "<=", ">", "<", "==", "="} {
			if strings.HasPrefix(raw, prefix) {
				op, v = prefix, strings.TrimSpace(strings.TrimPrefix(raw, prefix))
				break
			}
		}
		if op == "==" {
			op = "="
		}
		c, err := parseSemver(v)
		if err != nil {
			return false, fmt.Errorf("constraint %q: %w", raw, err)
		}
		cmp := compareSemver(target, c)
		switch op {
		case ">=":
			if cmp < 0 {
				return false, nil
			}
		case "<=":
			if cmp > 0 {
				return false, nil
			}
		case ">":
			if cmp <= 0 {
				return false, nil
			}
		case "<":
			if cmp >= 0 {
				return false, nil
			}
		case "=":
			if cmp != 0 {
				return false, nil
			}
		default:
			return false, fmt.Errorf("unsupported operator %q", op)
		}
	}
	return true, nil
}

type semver struct{ major, minor, patch int }

func parseSemver(raw string) (semver, error) {
	v := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return semver{}, fmt.Errorf("invalid semver %q", raw)
	}
	var out semver
	for i := 0; i < 3; i++ {
		n := 0
		if i < len(parts) {
			var err error
			n, err = strconv.Atoi(parts[i])
			if err != nil {
				return semver{}, fmt.Errorf("invalid semver %q", raw)
			}
		}
		switch i {
		case 0:
			out.major = n
		case 1:
			out.minor = n
		case 2:
			out.patch = n
		}
	}
	return out, nil
}

func compareSemver(a, b semver) int {
	if a.major != b.major {
		return sign(a.major - b.major)
	}
	if a.minor != b.minor {
		return sign(a.minor - b.minor)
	}
	return sign(a.patch - b.patch)
}

func sign(n int) int {
	if n < 0 {
		return -1
	}
	if n > 0 {
		return 1
	}
	return 0
}
