// Package sess owns the canonical transcript ledger in the sess schema.
//
// The first slice is service-side only: session start/end, event append with
// service-assigned seq and idempotency, gap records, deterministic JSONL
// export and an explicit, non-destructive-by-default retention baseline.
// Controller ingress, runtime adapters and the public HTTP face are later
// slices; this package exposes the service-layer API they will call.
package sess

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// Canonical event schema constants.
const (
	SchemaVersion          = 1
	MaxBatchEvents         = 256
	MaxBatchBytes          = 1 << 20 // 1 MiB per append batch
	MaxInlineContentBytes  = 32 * 1024
	MaxSessionIDLength     = 191
	MaxEventIDLength       = 191
	DefaultListEventsLimit = 100
	MaxListEventsLimit     = 200
)

// Event kinds in canonical_event_schema v1 (closed enum).
const (
	KindSystem           = "system"
	KindUser             = "user"
	KindAssistant        = "assistant"
	KindToolCall         = "tool_call"
	KindToolResult       = "tool_result"
	KindReasoningSummary = "reasoning_summary"
	KindCompaction       = "compaction"
	KindBoundary         = "boundary"
	KindError            = "error"
	KindOpaque           = "opaque"
	KindGap              = "gap"
)

// Session statuses and content modes.
const (
	StatusActive   = "active"
	StatusEnded    = "ended"
	StatusArchived = "archived"
	StatusDeleted  = "deleted"

	ContentModeMetadataOnly = "metadata_only"
	ContentModePlaintext    = "plaintext"

	RetentionDefault   = "default"
	RetentionHot       = "hot"
	RetentionLong      = "long"
	RetentionLegalHold = "legal_hold"
)

// Fence is the execution identity carried by every adapter append. The
// service re-checks it against the session's current runtime/instance/process/
// generation; a stale write is rejected with ErrStaleExecution.
type Fence struct {
	Runtime    string `json:"runtime"`
	InstanceID string `json:"instance_id,omitempty"`
	ProcessID  string `json:"process_id,omitempty"`
	Generation *int64 `json:"generation,omitempty"`
}

// Actor is the canonical event subject. It is metadata, never an ACL token.
type Actor struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
}

// Origin records the runtime source of an event.
type Origin struct {
	Runtime    string `json:"runtime"`
	InstanceID string `json:"instance_id,omitempty"`
	ProcessID  string `json:"process_id,omitempty"`
	Generation *int64 `json:"generation,omitempty"`
}

// Turn and Step are optional adapter-provided ordinals; seq stays authoritative.
type Turn struct {
	ID    string `json:"id,omitempty"`
	Index *int   `json:"index,omitempty"`
}

type Step struct {
	ID    string `json:"id,omitempty"`
	Index *int   `json:"index,omitempty"`
}

// BlobRef references bytes in the object store; content itself stays out of DB.
type BlobRef struct {
	ObjectKey string `json:"object_key"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
	MimeType  string `json:"mime_type,omitempty"`
}

// Omission is an explicit per-event omission record.
type Omission struct {
	Reason string `json:"reason"`
	Field  string `json:"field,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// Tool links tool_call/tool_result events by call_id.
type Tool struct {
	Name   string `json:"name,omitempty"`
	CallID string `json:"call_id"`
	State  string `json:"state,omitempty"`
}

// Refs point at other authorities (Matrix, Task, handoff, PC); they never copy them.
type Refs struct {
	MatrixEventID string `json:"matrix_event_id,omitempty"`
	MatrixRoomID  string `json:"matrix_room_id,omitempty"`
	TaskID        string `json:"task_id,omitempty"`
	HandoffID     string `json:"handoff_id,omitempty"`
	PCHandoffRef  string `json:"pc_handoff_ref,omitempty"`
}

// Visibility is a label, not an authorization predicate.
type Visibility struct {
	Scope    string   `json:"scope"`
	Class    string   `json:"class"`
	E2EERoom bool     `json:"e2ee_room"`
	ACLTags  []string `json:"acl_tags"`
}

// Redaction is the service-owned redaction state.
type Redaction struct {
	State string `json:"state"`
}

// Event is the canonical export record (service-owned fields included).
type Event struct {
	SchemaVersion int             `json:"schema_version"`
	SessionID     string          `json:"session_id"`
	Seq           int64           `json:"seq"`
	EventID       string          `json:"event_id"`
	Kind          string          `json:"kind"`
	Role          string          `json:"role,omitempty"`
	Actor         Actor           `json:"actor"`
	Origin        Origin          `json:"origin"`
	Turn          *Turn           `json:"turn,omitempty"`
	Step          *Step           `json:"step,omitempty"`
	Content       json.RawMessage `json:"content"`
	ContentRef    *BlobRef        `json:"content_ref,omitempty"`
	ContentSHA256 string          `json:"content_sha256,omitempty"`
	ContentBytes  int64           `json:"content_bytes"`
	Truncated     bool            `json:"truncated"`
	Omissions     []Omission      `json:"omissions,omitempty"`
	Tool          *Tool           `json:"tool,omitempty"`
	Refs          *Refs           `json:"refs,omitempty"`
	NativeRef     string          `json:"native_ref,omitempty"`
	Tokens        *int            `json:"tokens,omitempty"`
	OccurredAt    string          `json:"occurred_at,omitempty"`
	RecordedAt    string          `json:"recorded_at"`
	Visibility    Visibility      `json:"visibility"`
	Redaction     Redaction       `json:"redaction"`
	ReplacementOf string          `json:"replacement_of,omitempty"`
}

// IngestEvent is the adapter payload before the service fills service-owned
// fields. The custom decoder rejects unknown fields; Validate/Normalize
// rejects service-owned fields if a client tries to supply them.
type IngestEvent struct {
	SchemaVersion int             `json:"schema_version"`
	SessionID     string          `json:"session_id,omitempty"`
	Seq           *int64          `json:"seq,omitempty"`
	EventID       string          `json:"event_id"`
	Kind          string          `json:"kind"`
	Role          string          `json:"role,omitempty"`
	Actor         Actor           `json:"actor"`
	Origin        Origin          `json:"origin"`
	Turn          *Turn           `json:"turn,omitempty"`
	Step          *Step           `json:"step,omitempty"`
	Content       json.RawMessage `json:"content,omitempty"`
	ContentRef    *BlobRef        `json:"content_ref,omitempty"`
	ContentSHA256 string          `json:"content_sha256,omitempty"`
	ContentBytes  int64           `json:"content_bytes,omitempty"`
	Truncated     bool            `json:"truncated,omitempty"`
	Omissions     []Omission      `json:"omissions,omitempty"`
	Tool          *Tool           `json:"tool,omitempty"`
	Refs          *Refs           `json:"refs,omitempty"`
	NativeRef     string          `json:"native_ref,omitempty"`
	Tokens        *int            `json:"tokens,omitempty"`
	OccurredAt    string          `json:"occurred_at,omitempty"`
	RecordedAt    string          `json:"recorded_at,omitempty"`
	Visibility    *Visibility     `json:"visibility,omitempty"`
	Redaction     *Redaction      `json:"redaction,omitempty"`
	ReplacementOf string          `json:"replacement_of,omitempty"`
}

// UnmarshalJSON decodes the ingest subset strictly: unknown fields are a
// client error instead of being silently dropped.
func (e *IngestEvent) UnmarshalJSON(data []byte) error {
	type plain IngestEvent
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p plain
	if err := dec.Decode(&p); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("sess: trailing JSON after event")
	}
	*e = IngestEvent(p)
	return nil
}

// Session is one row of the session master table.
type Session struct {
	SessionID         string
	SchemaVersion     int
	WorkKey           string
	WorkKind          string
	WorkerIdentity    string
	ParentSessionID   string
	AgentUID          string
	HumanUID          string
	TeamID            string
	ProjectUID        string
	TaskID            string
	RoomID            string
	Title             string
	Status            string
	LastSeq           int64
	EventCount        int64
	ContentBytes      int64
	CurrentRuntime    string
	CurrentInstanceID string
	CurrentProcessID  string
	CurrentGeneration *int64
	E2EERoom          bool
	ContentMode       string
	RetentionClass    string
	LegalHold         bool
	ExpiresAt         *time.Time
	ArchivedAt        *time.Time
	DeletedAt         *time.Time
	RedactionState    string
	CreatedAt         time.Time
	UpdatedAt         time.Time
	LastEventAt       *time.Time
}

// Gap is one explicit session_gaps row.
type Gap struct {
	SessionID  string          `json:"session_id,omitempty"`
	StartSeq   int64           `json:"start_seq"`
	EndSeq     int64           `json:"end_seq"`
	Reason     string          `json:"reason"`
	DetectedBy string          `json:"detected_by"`
	Detail     json.RawMessage `json:"detail,omitempty"`
	CreatedAt  string          `json:"created_at,omitempty"`
	ResolvedAt string          `json:"resolved_at,omitempty"`
}

// CreateSessionInput starts a new session; (WorkerIdentity, WorkKey) is the
// idempotent start anchor.
type CreateSessionInput struct {
	WorkKey         string
	WorkKind        string
	WorkerIdentity  string
	ParentSessionID string
	AgentUID        string
	HumanUID        string
	TeamID          string
	ProjectUID      string
	TaskID          string
	RoomID          string
	Title           string
	RetentionClass  string
	E2EERoom        bool
	LegalHold       bool
	ContentMode     string
	Fence           *Fence
}

// AcceptedEvent reports the service-assigned seq for one accepted event.
type AcceptedEvent struct {
	EventID string `json:"event_id"`
	Seq     int64  `json:"seq"`
}

// AppendResult is the append response shape.
type AppendResult struct {
	Accepted   []AcceptedEvent `json:"accepted"`
	Duplicates []string        `json:"duplicates"`
	LastSeq    int64           `json:"last_seq"`
}

// ListEventsOptions filters an event listing. Seq order is always ascending.
type ListEventsOptions struct {
	AfterSeq int64
	Limit    int
}

// ExportResult is a deterministic JSONL export plus its manifest.
type ExportResult struct {
	EventsJSONL  []byte
	ManifestJSON []byte
	Manifest     Manifest
}
