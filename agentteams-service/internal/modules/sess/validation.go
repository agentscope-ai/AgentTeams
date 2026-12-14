package sess

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"time"
	"unicode/utf8"
)

var (
	kinds = map[string]bool{
		KindSystem: true, KindUser: true, KindAssistant: true, KindToolCall: true,
		KindToolResult: true, KindReasoningSummary: true, KindCompaction: true,
		KindBoundary: true, KindError: true, KindOpaque: true, KindGap: true,
	}
	roles             = map[string]bool{"system": true, "developer": true, "user": true, "assistant": true, "tool": true}
	actorTypes        = map[string]bool{"human": true, "agent": true, "system": true, "tool": true, "unknown": true}
	toolStates        = map[string]bool{"issued": true, "completed": true, "failed": true, "cancelled": true}
	visibilityClasses = map[string]bool{"session": true, "restricted": true, "e2ee_metadata": true}
)

type contentInfo struct {
	hasRedacted  bool
	metadataSafe bool
}

// NormalizeEvent validates one ingest event against the session's content
// policy and fence, then fills every service-owned field. It is the single
// place where adapter input becomes a canonical Event.
func NormalizeEvent(session *Session, fence Fence, in IngestEvent, now time.Time) (Event, error) {
	if session == nil {
		return Event{}, fmt.Errorf("%w: nil session", ErrInvalidSession)
	}
	if in.SchemaVersion != SchemaVersion {
		return Event{}, fmt.Errorf("%w: %d", ErrUnsupportedSchemaVersion, in.SchemaVersion)
	}
	if in.Seq != nil {
		return Event{}, fmt.Errorf("%w: seq is assigned by the service", ErrInvalidEvent)
	}
	if in.RecordedAt != "" {
		return Event{}, fmt.Errorf("%w: recorded_at is assigned by the service", ErrInvalidEvent)
	}
	if in.Redaction != nil {
		return Event{}, fmt.Errorf("%w: redaction is assigned by the service", ErrInvalidEvent)
	}
	if in.SessionID != "" && in.SessionID != session.SessionID {
		return Event{}, fmt.Errorf("%w: session_id does not match the append target", ErrInvalidEvent)
	}
	if in.EventID == "" {
		return Event{}, fmt.Errorf("%w: event_id is required", ErrInvalidEvent)
	}
	if err := maxRunes("event_id", in.EventID, MaxEventIDLength); err != nil {
		return Event{}, err
	}
	if !kinds[in.Kind] {
		return Event{}, fmt.Errorf("%w: kind %q is not in schema v1", ErrInvalidEvent, in.Kind)
	}
	if in.Role != "" && !roles[in.Role] {
		return Event{}, fmt.Errorf("%w: role %q is not valid", ErrInvalidEvent, in.Role)
	}
	switch in.Kind {
	case KindSystem:
		if in.Role != "system" && in.Role != "developer" {
			return Event{}, fmt.Errorf("%w: system events require role system|developer", ErrInvalidEvent)
		}
	case KindUser:
		if in.Role != "user" {
			return Event{}, fmt.Errorf("%w: user events require role user", ErrInvalidEvent)
		}
	case KindAssistant:
		if in.Role != "assistant" {
			return Event{}, fmt.Errorf("%w: assistant events require role assistant", ErrInvalidEvent)
		}
	}
	if !actorTypes[in.Actor.Type] {
		return Event{}, fmt.Errorf("%w: actor.type %q is not valid", ErrInvalidEvent, in.Actor.Type)
	}
	if err := maxRunes("actor.id", in.Actor.ID, 191); err != nil {
		return Event{}, err
	}
	origin, err := mergeOrigin(fence, in.Origin)
	if err != nil {
		return Event{}, err
	}
	if err := validateOrigin(origin); err != nil {
		return Event{}, err
	}
	if in.Turn != nil {
		if in.Turn.ID == "" && in.Turn.Index == nil {
			return Event{}, fmt.Errorf("%w: turn must carry id or index", ErrInvalidEvent)
		}
		if err := maxRunes("turn.id", in.Turn.ID, 128); err != nil {
			return Event{}, err
		}
		if in.Turn.Index != nil && *in.Turn.Index < 0 {
			return Event{}, fmt.Errorf("%w: turn.index must be >= 0", ErrInvalidEvent)
		}
	}
	if in.Step != nil {
		if in.Step.ID == "" && in.Step.Index == nil {
			return Event{}, fmt.Errorf("%w: step must carry id or index", ErrInvalidEvent)
		}
		if err := maxRunes("step.id", in.Step.ID, 128); err != nil {
			return Event{}, err
		}
		if in.Step.Index != nil && *in.Step.Index < 0 {
			return Event{}, fmt.Errorf("%w: step.index must be >= 0", ErrInvalidEvent)
		}
	}
	if in.ContentRef != nil {
		if err := validateBlobRef(*in.ContentRef); err != nil {
			return Event{}, err
		}
		if in.ContentSHA256 != "" && in.ContentSHA256 != in.ContentRef.SHA256 {
			return Event{}, fmt.Errorf("%w: content_sha256 must equal content_ref.sha256", ErrInvalidEvent)
		}
	}
	if in.ContentSHA256 != "" && !isSHA256(in.ContentSHA256) {
		return Event{}, fmt.Errorf("%w: content_sha256 must be 64 lowercase hex characters", ErrInvalidEvent)
	}
	if in.ContentBytes < 0 {
		return Event{}, fmt.Errorf("%w: content_bytes must be >= 0", ErrInvalidEvent)
	}
	if err := validateOmissions(in.Omissions); err != nil {
		return Event{}, err
	}
	if in.Truncated && len(in.Omissions) == 0 && in.Kind != KindGap {
		return Event{}, fmt.Errorf("%w: truncated requires omissions or kind=gap", ErrInvalidEvent)
	}
	if err := validateTool(in.Kind, in.Tool); err != nil {
		return Event{}, err
	}
	if err := validateRefs(in.Refs); err != nil {
		return Event{}, err
	}
	if in.Kind == KindBoundary && (in.Refs == nil || in.Refs.HandoffID == "") {
		return Event{}, fmt.Errorf("%w: boundary events require refs.handoff_id", ErrInvalidEvent)
	}
	if err := maxRunes("native_ref", in.NativeRef, 1024); err != nil {
		return Event{}, err
	}
	if in.Tokens != nil && *in.Tokens < 0 {
		return Event{}, fmt.Errorf("%w: tokens must be >= 0", ErrInvalidEvent)
	}
	var occurredAt string
	if in.OccurredAt != "" {
		t, err := time.Parse(time.RFC3339Nano, in.OccurredAt)
		if err != nil {
			return Event{}, fmt.Errorf("%w: occurred_at must be RFC3339", ErrInvalidEvent)
		}
		occurredAt = formatTime(t)
	}
	if err := maxRunes("replacement_of", in.ReplacementOf, MaxEventIDLength); err != nil {
		return Event{}, err
	}

	contentInfo, canonicalContent, err := normalizeContent(session, in, in.ContentRef)
	if err != nil {
		return Event{}, err
	}
	contentBytes := in.ContentBytes
	if in.ContentRef != nil {
		contentBytes = in.ContentRef.SizeBytes
	} else if contentBytes == 0 && string(canonicalContent) != "[]" {
		contentBytes = int64(len(canonicalContent))
	}
	contentSHA := in.ContentSHA256
	if in.ContentRef != nil {
		contentSHA = in.ContentRef.SHA256
	} else if contentSHA == "" && session.ContentMode == ContentModePlaintext && string(canonicalContent) != "[]" {
		contentSHA = sha256Hex(canonicalContent)
	}

	vis, err := normalizeVisibility(session, in.Visibility)
	if err != nil {
		return Event{}, err
	}
	redaction := "none"
	if session.ContentMode != ContentModePlaintext {
		redaction = "metadata_only"
	} else if contentInfo.hasRedacted || omissionSecrets(in.Omissions) {
		redaction = "redacted"
	}

	event := Event{
		SchemaVersion: SchemaVersion,
		SessionID:     session.SessionID,
		EventID:       in.EventID,
		Kind:          in.Kind,
		Role:          in.Role,
		Actor:         in.Actor,
		Origin:        origin,
		Turn:          in.Turn,
		Step:          in.Step,
		Content:       json.RawMessage(canonicalContent),
		ContentRef:    in.ContentRef,
		ContentSHA256: contentSHA,
		ContentBytes:  contentBytes,
		Truncated:     in.Truncated,
		Omissions:     in.Omissions,
		Tool:          in.Tool,
		Refs:          in.Refs,
		NativeRef:     in.NativeRef,
		Tokens:        in.Tokens,
		OccurredAt:    occurredAt,
		RecordedAt:    formatTime(now),
		Visibility:    vis,
		Redaction:     Redaction{State: redaction},
		ReplacementOf: in.ReplacementOf,
	}
	if event.Omissions == nil {
		event.Omissions = nil
	}
	if event.Visibility.ACLTags == nil {
		event.Visibility.ACLTags = []string{}
	}
	return event, nil
}

func mergeOrigin(fence Fence, origin Origin) (Origin, error) {
	if origin.Runtime == "" {
		origin.Runtime = fence.Runtime
	} else if fence.Runtime != "" && origin.Runtime != fence.Runtime {
		return Origin{}, fmt.Errorf("%w: origin.runtime does not match the fence", ErrInvalidEvent)
	}
	if origin.InstanceID == "" {
		origin.InstanceID = fence.InstanceID
	} else if fence.InstanceID != "" && origin.InstanceID != fence.InstanceID {
		return Origin{}, fmt.Errorf("%w: origin.instance_id does not match the fence", ErrInvalidEvent)
	}
	if origin.ProcessID == "" {
		origin.ProcessID = fence.ProcessID
	} else if fence.ProcessID != "" && origin.ProcessID != fence.ProcessID {
		return Origin{}, fmt.Errorf("%w: origin.process_id does not match the fence", ErrInvalidEvent)
	}
	if fence.Generation != nil {
		if origin.Generation != nil && *origin.Generation != *fence.Generation {
			return Origin{}, fmt.Errorf("%w: origin.generation does not match the fence", ErrInvalidEvent)
		}
		origin.Generation = fence.Generation
	}
	return origin, nil
}

func validateOrigin(o Origin) error {
	if o.Runtime == "" {
		return fmt.Errorf("%w: origin.runtime is required", ErrInvalidEvent)
	}
	if err := maxRunes("origin.runtime", o.Runtime, 32); err != nil {
		return err
	}
	if err := maxRunes("origin.instance_id", o.InstanceID, 64); err != nil {
		return err
	}
	if err := maxRunes("origin.process_id", o.ProcessID, 64); err != nil {
		return err
	}
	if o.Generation != nil && *o.Generation < 0 {
		return fmt.Errorf("%w: origin.generation must be >= 0", ErrInvalidEvent)
	}
	return nil
}

func normalizeContent(session *Session, in IngestEvent, ref *BlobRef) (contentInfo, []byte, error) {
	info := contentInfo{metadataSafe: true}
	canonical := []byte("[]")
	if in.Content != nil {
		trimmed := bytes.TrimSpace(in.Content)
		if len(trimmed) == 0 || trimmed[0] != '[' {
			return info, nil, fmt.Errorf("%w: content must be an array", ErrInvalidEvent)
		}
		var err error
		info, err = validateContentParts(trimmed)
		if err != nil {
			return contentInfo{}, nil, err
		}
		canonical, err = canonicalizeJSON(trimmed)
		if err != nil {
			return contentInfo{}, nil, fmt.Errorf("%w: content is not valid JSON", ErrInvalidEvent)
		}
		if len(canonical) > MaxInlineContentBytes {
			return contentInfo{}, nil, fmt.Errorf("%w: inline content exceeds %d bytes; use content_ref", ErrContentTooLarge, MaxInlineContentBytes)
		}
	}
	metadataOnly := session.ContentMode != ContentModePlaintext
	if metadataOnly {
		if ref != nil {
			return contentInfo{}, nil, fmt.Errorf("%w: metadata-only session cannot store content_ref", ErrPlaintextNotAllowed)
		}
		if !info.metadataSafe {
			return contentInfo{}, nil, fmt.Errorf("%w: metadata-only session cannot store plaintext content", ErrPlaintextNotAllowed)
		}
		if len(in.Omissions) == 0 {
			return contentInfo{}, nil, fmt.Errorf("%w: metadata-only event requires omissions", ErrInvalidEvent)
		}
		if session.E2EERoom && in.ContentSHA256 != "" {
			return contentInfo{}, nil, fmt.Errorf("%w: E2EE metadata-only event cannot carry a plaintext hash", ErrPlaintextNotAllowed)
		}
	} else if in.Content == nil && ref == nil {
		return contentInfo{}, nil, fmt.Errorf("%w: content is required when content_ref is absent", ErrInvalidEvent)
	}
	return info, canonical, nil
}

func validateContentParts(raw []byte) (contentInfo, error) {
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return contentInfo{}, fmt.Errorf("%w: content must be an array of parts", ErrInvalidEvent)
	}
	info := contentInfo{metadataSafe: true}
	for i, rawPart := range parts {
		var part map[string]json.RawMessage
		if err := json.Unmarshal(rawPart, &part); err != nil {
			return contentInfo{}, fmt.Errorf("%w: content[%d] must be an object", ErrInvalidEvent, i)
		}
		typ, err := requiredString(part, "type")
		if err != nil {
			return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
		}
		switch typ {
		case "text":
			if err := allowedKeys(part, "type", "text"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if _, err := requiredString(part, "text"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			info.metadataSafe = false
		case "json":
			if err := allowedKeys(part, "type", "value"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if _, ok := part["value"]; !ok {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: json part requires value", ErrInvalidEvent, i)
			}
			info.metadataSafe = false
		case "image", "file", "audio", "video":
			if err := allowedKeys(part, "type", "mime_type", "ref"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if err := optionalStringMax(part, "mime_type", 255, true); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			blobRaw, ok := part["ref"]
			if !ok {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: media part requires ref", ErrInvalidEvent, i)
			}
			var blob BlobRef
			if err := decodeStrictJSON(blobRaw, &blob); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d].ref: %v", ErrInvalidEvent, i, err)
			}
			if err := validateBlobRef(blob); err != nil {
				return contentInfo{}, err
			}
			info.metadataSafe = false
		case "redacted":
			if err := allowedKeys(part, "type", "reason", "bytes", "sha256"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if err := optionalStringMax(part, "reason", 64, true); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if err := optionalNonNegativeInt(part, "bytes"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if err := optionalSHA(part, "sha256"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			info.hasRedacted = true
		case "omitted":
			if err := allowedKeys(part, "type", "reason", "bytes", "sha256"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if err := optionalStringMax(part, "reason", 64, true); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if err := optionalNonNegativeInt(part, "bytes"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if err := optionalSHA(part, "sha256"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
		case "opaque":
			if err := allowedKeys(part, "type", "reason", "format", "data"); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if err := optionalStringMax(part, "reason", 64, true); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if err := optionalStringMax(part, "format", 128, true); err != nil {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: %v", ErrInvalidEvent, i, err)
			}
			if _, ok := part["data"]; !ok {
				return contentInfo{}, fmt.Errorf("%w: content[%d]: opaque part requires data", ErrInvalidEvent, i)
			}
			info.metadataSafe = false
		default:
			return contentInfo{}, fmt.Errorf("%w: content[%d]: unknown part type %q", ErrInvalidEvent, i, typ)
		}
	}
	return info, nil
}

func validateBlobRef(ref BlobRef) error {
	if ref.ObjectKey == "" {
		return fmt.Errorf("%w: content_ref.object_key is required", ErrInvalidEvent)
	}
	if err := maxRunes("content_ref.object_key", ref.ObjectKey, 1024); err != nil {
		return err
	}
	if !isSHA256(ref.SHA256) {
		return fmt.Errorf("%w: content_ref.sha256 must be 64 lowercase hex characters", ErrInvalidEvent)
	}
	if ref.SizeBytes < 0 {
		return fmt.Errorf("%w: content_ref.size_bytes must be >= 0", ErrInvalidEvent)
	}
	if err := maxRunes("content_ref.mime_type", ref.MimeType, 255); err != nil {
		return err
	}
	return nil
}

func validateOmissions(omissions []Omission) error {
	for i, o := range omissions {
		if o.Reason == "" {
			return fmt.Errorf("%w: omissions[%d].reason is required", ErrInvalidEvent, i)
		}
		if err := maxRunes("omissions.reason", o.Reason, 64); err != nil {
			return err
		}
		if err := maxRunes("omissions.field", o.Field, 64); err != nil {
			return err
		}
		if o.Bytes < 0 {
			return fmt.Errorf("%w: omissions[%d].bytes must be >= 0", ErrInvalidEvent, i)
		}
		if o.SHA256 != "" && !isSHA256(o.SHA256) {
			return fmt.Errorf("%w: omissions[%d].sha256 must be 64 lowercase hex characters", ErrInvalidEvent, i)
		}
	}
	return nil
}

func validateTool(kind string, tool *Tool) error {
	if kind == KindToolCall || kind == KindToolResult {
		if tool == nil {
			return fmt.Errorf("%w: %s requires tool", ErrInvalidEvent, kind)
		}
		if tool.CallID == "" {
			return fmt.Errorf("%w: %s requires tool.call_id", ErrInvalidEvent, kind)
		}
	}
	if tool == nil {
		return nil
	}
	if err := maxRunes("tool.name", tool.Name, 191); err != nil {
		return err
	}
	if err := maxRunes("tool.call_id", tool.CallID, 191); err != nil {
		return err
	}
	if tool.State != "" && !toolStates[tool.State] {
		return fmt.Errorf("%w: tool.state %q is not valid", ErrInvalidEvent, tool.State)
	}
	switch kind {
	case KindToolCall:
		if tool.Name == "" {
			return fmt.Errorf("%w: tool_call requires tool.name", ErrInvalidEvent)
		}
		if tool.State != "" && tool.State != "issued" {
			return fmt.Errorf("%w: tool_call state must be issued", ErrInvalidEvent)
		}
	case KindToolResult:
		if tool.State != "" && tool.State == "issued" {
			return fmt.Errorf("%w: tool_result state must be completed|failed|cancelled", ErrInvalidEvent)
		}
	}
	return nil
}

func validateRefs(refs *Refs) error {
	if refs == nil {
		return nil
	}
	for _, f := range []struct {
		name string
		v    string
		max  int
	}{
		{"matrix_event_id", refs.MatrixEventID, 255},
		{"matrix_room_id", refs.MatrixRoomID, 191},
		{"task_id", refs.TaskID, 191},
		{"handoff_id", refs.HandoffID, 128},
		{"pc_handoff_ref", refs.PCHandoffRef, 512},
	} {
		if err := maxRunes("refs."+f.name, f.v, f.max); err != nil {
			return err
		}
	}
	return nil
}

func normalizeVisibility(session *Session, in *Visibility) (Visibility, error) {
	if in == nil {
		class := "session"
		if session.E2EERoom {
			class = "e2ee_metadata"
		} else if session.ContentMode == ContentModeMetadataOnly {
			class = "restricted"
		}
		tags := []string{}
		if session.TaskID != "" {
			tags = []string{"task_participants"}
		}
		return Visibility{Scope: "session", Class: class, E2EERoom: session.E2EERoom, ACLTags: tags}, nil
	}
	if in.Scope != "session" {
		return Visibility{}, fmt.Errorf("%w: visibility.scope must be session", ErrInvalidEvent)
	}
	if !visibilityClasses[in.Class] {
		return Visibility{}, fmt.Errorf("%w: visibility.class %q is not valid", ErrInvalidEvent, in.Class)
	}
	if in.E2EERoom != session.E2EERoom {
		return Visibility{}, fmt.Errorf("%w: visibility.e2ee_room must match the session", ErrInvalidEvent)
	}
	if session.E2EERoom && in.Class != "e2ee_metadata" && in.Class != "restricted" {
		return Visibility{}, fmt.Errorf("%w: E2EE session cannot advertise class=session", ErrInvalidEvent)
	}
	tags := append([]string(nil), in.ACLTags...)
	if tags == nil {
		tags = []string{}
	}
	return Visibility{Scope: "session", Class: in.Class, E2EERoom: in.E2EERoom, ACLTags: tags}, nil
}

func omissionSecrets(omissions []Omission) bool {
	for _, o := range omissions {
		if o.Reason == "secret" {
			return true
		}
	}
	return false
}

// resolveContentMode implements the D6 fail-closed default: E2EE sessions are
// metadata-only; non-E2EE sessions may explicitly request plaintext. The DDL
// default remains metadata_only.
func resolveContentMode(e2ee bool, requested string) (string, error) {
	switch requested {
	case "":
		if e2ee {
			return ContentModeMetadataOnly, nil
		}
		return ContentModePlaintext, nil
	case ContentModeMetadataOnly:
		return ContentModeMetadataOnly, nil
	case ContentModePlaintext:
		if e2ee {
			return "", fmt.Errorf("%w: E2EE plaintext storage requires an explicit future opt-in", ErrPlaintextNotAllowed)
		}
		return ContentModePlaintext, nil
	default:
		return "", fmt.Errorf("%w: content_mode %q is not valid", ErrInvalidSession, requested)
	}
}

func validateSessionInput(in CreateSessionInput) error {
	if in.WorkKey == "" {
		return fmt.Errorf("%w: work_key is required", ErrInvalidSession)
	}
	if err := maxRunes("work_key", in.WorkKey, 191); err != nil {
		return err
	}
	if in.WorkKind != "task" && in.WorkKind != "message" {
		return fmt.Errorf("%w: work_kind must be task|message", ErrInvalidSession)
	}
	if in.WorkerIdentity == "" {
		return fmt.Errorf("%w: worker_identity is required", ErrInvalidSession)
	}
	if err := maxRunes("worker_identity", in.WorkerIdentity, 191); err != nil {
		return err
	}
	for _, f := range []struct {
		name string
		v    string
		max  int
	}{
		{"parent_session_id", in.ParentSessionID, 191},
		{"agent_uid", in.AgentUID, 191},
		{"human_uid", in.HumanUID, 191},
		{"team_id", in.TeamID, 191},
		{"project_uid", in.ProjectUID, 191},
		{"task_id", in.TaskID, 191},
		{"room_id", in.RoomID, 191},
		{"title", in.Title, 512},
	} {
		if err := maxRunes(f.name, f.v, f.max); err != nil {
			return err
		}
	}
	if in.RetentionClass != "" {
		switch in.RetentionClass {
		case RetentionDefault, RetentionHot, RetentionLong, RetentionLegalHold:
		default:
			return fmt.Errorf("%w: retention_class %q is not valid", ErrInvalidSession, in.RetentionClass)
		}
	}
	if in.Fence != nil {
		if in.Fence.Runtime == "" {
			return fmt.Errorf("%w: fence.runtime is required", ErrInvalidSession)
		}
		if err := validateOrigin(Origin{Runtime: in.Fence.Runtime, InstanceID: in.Fence.InstanceID, ProcessID: in.Fence.ProcessID, Generation: in.Fence.Generation}); err != nil {
			return err
		}
	}
	return nil
}

func decodeStrictJSON(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("trailing JSON")
	}
	return nil
}

func requiredString(m map[string]json.RawMessage, key string) (string, error) {
	raw, ok := m[key]
	if !ok {
		return "", fmt.Errorf("%s is required", key)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return s, nil
}

func optionalStringMax(m map[string]json.RawMessage, key string, max int, required bool) error {
	raw, ok := m[key]
	if !ok {
		if required {
			return fmt.Errorf("%s is required", key)
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("%s must be a string", key)
	}
	if max > 0 && utf8.RuneCountInString(s) > max {
		return fmt.Errorf("%s exceeds %d characters", key, max)
	}
	return nil
}

func optionalNonNegativeInt(m map[string]json.RawMessage, key string) error {
	raw, ok := m[key]
	if !ok {
		return nil
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return fmt.Errorf("%s must be an integer", key)
	}
	if n < 0 {
		return fmt.Errorf("%s must be >= 0", key)
	}
	return nil
}

func optionalSHA(m map[string]json.RawMessage, key string) error {
	raw, ok := m[key]
	if !ok {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("%s must be a string", key)
	}
	if !isSHA256(s) {
		return fmt.Errorf("%s must be 64 lowercase hex characters", key)
	}
	return nil
}

func allowedKeys(m map[string]json.RawMessage, keys ...string) error {
	allowed := make(map[string]bool, len(keys))
	for _, k := range keys {
		allowed[k] = true
	}
	for k := range m {
		if !allowed[k] {
			return fmt.Errorf("unknown field %q", k)
		}
	}
	return nil
}

func maxRunes(name, value string, max int) error {
	if utf8.RuneCountInString(value) > max {
		return fmt.Errorf("%w: %s exceeds %d characters", ErrInvalidEvent, name, max)
	}
	return nil
}

func isSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func formatTime(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format("2006-01-02T15:04:05.000000Z")
}

// eventPayloadHash fingerprints the normalized ingest subset (service fields
// seq/recorded_at/redaction excluded). A retried event_id with the same hash
// is a duplicate; a different hash is a conflict.
func eventPayloadHash(e Event) (string, error) {
	payload := map[string]any{
		"schema_version": e.SchemaVersion,
		"session_id":     e.SessionID,
		"event_id":       e.EventID,
		"kind":           e.Kind,
		"role":           e.Role,
		"actor":          e.Actor,
		"origin":         e.Origin,
		"turn":           e.Turn,
		"step":           e.Step,
		"content":        json.RawMessage(e.Content),
		"content_ref":    e.ContentRef,
		"content_sha256": e.ContentSHA256,
		"content_bytes":  e.ContentBytes,
		"truncated":      e.Truncated,
		"omissions":      e.Omissions,
		"tool":           e.Tool,
		"refs":           e.Refs,
		"native_ref":     e.NativeRef,
		"tokens":         e.Tokens,
		"occurred_at":    e.OccurredAt,
		"visibility":     e.Visibility,
		"replacement_of": e.ReplacementOf,
	}
	b, err := canonicalJSON(payload)
	if err != nil {
		return "", err
	}
	return sha256Hex(b), nil
}
