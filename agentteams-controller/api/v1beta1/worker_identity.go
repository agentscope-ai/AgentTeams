package v1beta1

import (
	"fmt"
	"strings"
)

// ValidateNewWorkerIdentity reserves Teami for new resources, while legacy
// Workers named teami can still reconcile alongside a Manager at @manager.
func ValidateNewWorkerIdentity(resource, alias string) error {
	for _, name := range []string{resource, alias} {
		if strings.EqualFold(strings.TrimSpace(name), "teami") {
			return fmt.Errorf("worker name %q is reserved for the Manager; choose a different name", name)
		}
	}
	return ValidateWorkerIdentity(resource, alias)
}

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
