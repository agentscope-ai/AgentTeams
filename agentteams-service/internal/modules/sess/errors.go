package sess

import "errors"

var (
	// ErrNotFound is also the read answer for a soft-deleted session: callers
	// must not learn existence.
	ErrNotFound = errors.New("sess: not found")
	// ErrStaleExecution marks a write from an old generation/instance/process.
	ErrStaleExecution = errors.New("sess: stale execution")
	// ErrEventConflict marks an event_id retried with a different payload.
	ErrEventConflict = errors.New("sess: event conflict")
	// ErrSessionEnded marks an append to an ended/archived session.
	ErrSessionEnded = errors.New("sess: session ended")
	// ErrInvalidEvent is a schema/validation failure.
	ErrInvalidEvent = errors.New("sess: invalid event")
	// ErrInvalidSession is a session create/end/retention validation failure.
	ErrInvalidSession = errors.New("sess: invalid session")
	// ErrUnsupportedSchemaVersion rejects unknown canonical schema versions.
	ErrUnsupportedSchemaVersion = errors.New("sess: unsupported schema version")
	// ErrBatchTooLarge rejects batches above the event-count or byte cap.
	ErrBatchTooLarge = errors.New("sess: batch too large")
	// ErrContentTooLarge rejects inline content that must go to content_ref.
	ErrContentTooLarge = errors.New("sess: content too large")
	// ErrPlaintextNotAllowed is fail-closed content policy (D6 default).
	ErrPlaintextNotAllowed = errors.New("sess: plaintext not allowed")
	// ErrLegalHold rejects soft delete / hard purge while a legal hold is set.
	ErrLegalHold = errors.New("sess: legal hold")
	// ErrInvalidRange rejects a bad export/listing range.
	ErrInvalidRange = errors.New("sess: invalid range")
)
