package module

import (
	"context"
	"fmt"
)

// ProcessProbe verifies a supervised module process after an activation. The
// probe is expected to restart the process on the newly activated bytes and
// wait for readiness; ok=false fails the activation and rolls the symlink back.
type ProcessProbe func(ctx context.Context, moduleID string) (ok bool, detail string)

// HealthGate builds the Upgrader.Health callback (A3 health-to-process):
// registry modules (e.g. powercontext) are checked through Module.Health;
// module ids owned by a supervised process are delegated to probe so the check
// lands on the real process, not just the activated files. Unknown ids pass:
// the kernel itself is not a module process.
func HealthGate(reg *Registry, probe ProcessProbe) func(ctx context.Context, moduleID, version string) error {
	return func(ctx context.Context, moduleID, version string) error {
		// Process-owned modules are restarted onto the activated bytes before
		// their health is judged; registry modules (powercontext) then also go
		// through the Module.Health check below.
		if probe != nil {
			if ok, detail := probe(ctx, moduleID); !ok {
				return fmt.Errorf("module %s %s: process unhealthy: %s", moduleID, version, detail)
			}
		}
		if reg != nil {
			for _, module := range reg.Modules() {
				if module.ID() != moduleID {
					continue
				}
				h := module.Health(ctx)
				if h.Status != StatusOK {
					return fmt.Errorf("module %s %s: health %s: %s", moduleID, version, h.Status, h.Detail)
				}
				return nil
			}
		}
		return nil
	}
}
