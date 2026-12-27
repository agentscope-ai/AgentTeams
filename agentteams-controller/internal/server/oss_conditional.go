package server

import "context"

// conditionalWriter is the strict conditional write that conflict-sensitive
// object-storage updates require (for example the worker/room state commits
// and the project meta conditional commit). It is an optional interface
// (deliberately NOT part of oss.StorageClient) so backends whose conditional
// write can degrade to a compare-then-put — or that report no ETag — are
// rejected for these writes while keeping the weak path available for the
// callers that accept it.
type conditionalWriter interface {
	PutObjectIfMatchStrict(context.Context, string, []byte, string) error
}
