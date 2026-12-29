package v1beta1

import (
	"fmt"
	"strings"
)

// ValidateWorkerIdentity checks both the CR name (credential storage) and the
// runtime alias (Matrix and workspace). Managers use default and manager.
func ValidateWorkerIdentity(resource, alias string) error {
	for _, name := range []string{resource, alias} {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "default", "manager":
			return fmt.Errorf("worker name %q is reserved for the Manager; choose a different name", name)
		}
	}
	return nil
}
