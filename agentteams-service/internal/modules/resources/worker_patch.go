package resources

import (
	"context"
	"encoding/json"
)

// WorkerPatchWriter is the service-native Worker patch face. The patch is
// carried in the outbox so the controller can merge it onto the existing CR
// and preserve fields the service schema does not own.
type WorkerPatchWriter interface {
	UpdateSpecPatch(ctx context.Context, name string, spec Spec, expectedVersion int64, a *AuditMeta, patch json.RawMessage) (*Worker, error)
}
