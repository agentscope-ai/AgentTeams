package sess

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var (
	testNow    = time.Date(2026, 12, 14, 22, 0, 0, 123456000, time.UTC)
	testGenOne = int64(1)
	testFence  = Fence{Runtime: "dsh", InstanceID: "inst-1", ProcessID: "proc-7", Generation: &testGenOne}
)

func testSessionPlaintext() *Session {
	return &Session{
		SessionID: "ses_test", ContentMode: ContentModePlaintext, E2EERoom: false,
		Status: StatusActive, TaskID: "task-1",
	}
}

func testUserEvent() IngestEvent {
	return IngestEvent{
		SchemaVersion: 1, EventID: "e1", Kind: KindUser, Role: "user",
		Actor:   Actor{Type: "human", ID: "h1"},
		Origin:  Origin{Runtime: "dsh", InstanceID: "inst-1", ProcessID: "proc-7", Generation: &testGenOne},
		Content: json.RawMessage(`[{"type":"text","text":"hello"}]`),
	}
}

func TestNormalizeEventFillsServiceFields(t *testing.T) {
	ev := testUserEvent()
	ev.OccurredAt = "2026-12-14T22:00:00.123456789Z"
	got, err := NormalizeEvent(testSessionPlaintext(), testFence, ev, testNow)
	if err != nil {
		t.Fatalf("NormalizeEvent: %v", err)
	}
	if got.RecordedAt != "2026-12-14T22:00:00.123456Z" {
		t.Errorf("recorded_at = %q", got.RecordedAt)
	}
	if got.OccurredAt != "2026-12-14T22:00:00.123456Z" {
		t.Errorf("occurred_at = %q", got.OccurredAt)
	}
	if got.SessionID != "ses_test" || got.EventID != "e1" || got.Seq != 0 {
		t.Errorf("service fields = %+v", got)
	}
	wantContent := `[{"text":"hello","type":"text"}]`
	if string(got.Content) != wantContent {
		t.Errorf("canonical content = %q, want %q", got.Content, wantContent)
	}
	if got.ContentBytes != int64(len(wantContent)) {
		t.Errorf("content_bytes = %d, want %d", got.ContentBytes, len(wantContent))
	}
	if got.ContentSHA256 != sha256Hex([]byte(wantContent)) {
		t.Errorf("content_sha256 = %q", got.ContentSHA256)
	}
	if got.Visibility.Scope != "session" || got.Visibility.Class != "session" || got.Visibility.E2EERoom {
		t.Errorf("visibility = %+v", got.Visibility)
	}
	if len(got.Visibility.ACLTags) != 1 || got.Visibility.ACLTags[0] != "task_participants" {
		t.Errorf("acl_tags = %v", got.Visibility.ACLTags)
	}
	if got.Redaction.State != "none" {
		t.Errorf("redaction = %+v", got.Redaction)
	}
	h1, err := eventPayloadHash(got)
	if err != nil {
		t.Fatal(err)
	}
	got2, err := NormalizeEvent(testSessionPlaintext(), testFence, ev, testNow.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := eventPayloadHash(got2)
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Errorf("payload hash depends on recorded_at: %s != %s", h1, h2)
	}
}

func TestNormalizeEventRejectsServiceOwnedFields(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*IngestEvent)
		want error
	}{
		{"seq", func(e *IngestEvent) { v := int64(1); e.Seq = &v }, ErrInvalidEvent},
		{"recorded_at", func(e *IngestEvent) { e.RecordedAt = "2026-12-14T22:00:00Z" }, ErrInvalidEvent},
		{"redaction", func(e *IngestEvent) { e.Redaction = &Redaction{State: "none"} }, ErrInvalidEvent},
		{"session_mismatch", func(e *IngestEvent) { e.SessionID = "ses_other" }, ErrInvalidEvent},
		{"schema_version", func(e *IngestEvent) { e.SchemaVersion = 2 }, ErrUnsupportedSchemaVersion},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := testUserEvent()
			tc.mut(&ev)
			_, err := NormalizeEvent(testSessionPlaintext(), testFence, ev, testNow)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestIngestEventStrictDecode(t *testing.T) {
	base := `{"schema_version":1,"event_id":"e1","kind":"user","role":"user","actor":{"type":"human"},"origin":{"runtime":"dsh"},"content":[]}`
	var ev IngestEvent
	if err := json.Unmarshal([]byte(base), &ev); err != nil {
		t.Fatalf("valid decode: %v", err)
	}
	if err := json.Unmarshal([]byte(strings.TrimSuffix(base, "}")+`,"bogus":1}`), &ev); err == nil {
		t.Fatal("unknown field accepted")
	}
	if err := json.Unmarshal([]byte(base+` {}`), &ev); err == nil {
		t.Fatal("trailing JSON accepted")
	}
	// Service-owned fields are decoded only so Normalize can reject them.
	if err := json.Unmarshal([]byte(strings.TrimSuffix(base, "}")+`,"seq":9}`), &ev); err != nil {
		t.Fatalf("decode seq: %v", err)
	}
	if ev.Seq == nil {
		t.Fatal("seq did not decode")
	}
}

func TestNormalizeEventKindRules(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*IngestEvent)
		want error
	}{
		{"missing_user_role", func(e *IngestEvent) { e.Role = "" }, ErrInvalidEvent},
		{"wrong_role", func(e *IngestEvent) { e.Role = "assistant" }, ErrInvalidEvent},
		{"unknown_kind", func(e *IngestEvent) { e.Kind = "future" }, ErrInvalidEvent},
		{"unknown_actor", func(e *IngestEvent) { e.Actor.Type = "robot" }, ErrInvalidEvent},
		{"origin_mismatch", func(e *IngestEvent) { e.Origin.InstanceID = "other" }, ErrInvalidEvent},
		{"truncated_without_omission", func(e *IngestEvent) { e.Truncated = true }, ErrInvalidEvent},
		{"bad_occurred_at", func(e *IngestEvent) { e.OccurredAt = "yesterday" }, ErrInvalidEvent},
		{"content_not_array", func(e *IngestEvent) { e.Content = json.RawMessage(`{"type":"text"}`) }, ErrInvalidEvent},
		{"empty_content_no_ref", func(e *IngestEvent) { e.Content = nil }, ErrInvalidEvent},
		{"bad_content_sha", func(e *IngestEvent) { e.ContentSHA256 = "abc" }, ErrInvalidEvent},
		{"bad_tokens", func(e *IngestEvent) { v := -1; e.Tokens = &v }, ErrInvalidEvent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := testUserEvent()
			tc.mut(&ev)
			_, err := NormalizeEvent(testSessionPlaintext(), testFence, ev, testNow)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestNormalizeToolAndBoundaryRules(t *testing.T) {
	session := testSessionPlaintext()
	base := func(kind string) IngestEvent {
		ev := testUserEvent()
		ev.Kind = kind
		ev.Role = ""
		ev.Content = json.RawMessage(`[]`)
		return ev
	}
	toolCall := base(KindToolCall)
	if _, err := NormalizeEvent(session, testFence, toolCall, testNow); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("tool_call without tool err = %v", err)
	}
	toolCall.Tool = &Tool{Name: "read_file", CallID: "c1", State: "issued"}
	if _, err := NormalizeEvent(session, testFence, toolCall, testNow); err != nil {
		t.Fatalf("valid tool_call: %v", err)
	}
	toolCall.Tool.State = "completed"
	if _, err := NormalizeEvent(session, testFence, toolCall, testNow); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("tool_call completed state err = %v", err)
	}
	toolResult := base(KindToolResult)
	toolResult.Tool = &Tool{CallID: "c1", State: "issued"}
	if _, err := NormalizeEvent(session, testFence, toolResult, testNow); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("tool_result issued state err = %v", err)
	}
	toolResult.Tool.State = "failed"
	if _, err := NormalizeEvent(session, testFence, toolResult, testNow); err != nil {
		t.Fatalf("valid tool_result: %v", err)
	}
	boundary := base(KindBoundary)
	if _, err := NormalizeEvent(session, testFence, boundary, testNow); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("boundary without refs err = %v", err)
	}
	boundary.Refs = &Refs{HandoffID: "handoff-1"}
	if _, err := NormalizeEvent(session, testFence, boundary, testNow); err != nil {
		t.Fatalf("valid boundary: %v", err)
	}
}

func TestNormalizeContentParts(t *testing.T) {
	session := testSessionPlaintext()
	cases := []struct {
		name    string
		content string
		wantErr bool
	}{
		{"empty", `[]`, false},
		{"text", `[{"type":"text","text":"ok"}]`, false},
		{"json", `[{"type":"json","value":{"a":1}}]`, false},
		{"media_ref", `[{"type":"image","mime_type":"image/png","ref":{"object_key":"k","sha256":"` + strings.Repeat("a", 64) + `","size_bytes":3}}]`, false},
		{"omitted", `[{"type":"omitted","reason":"e2ee_metadata_only"}]`, false},
		{"redacted", `[{"type":"redacted","reason":"secret","bytes":3}]`, false},
		{"opaque", `[{"type":"opaque","reason":"unknown","format":"pi:custom","data":{}}]`, false},
		{"unknown_type", `[{"type":"video2","foo":1}]`, true},
		{"text_missing", `[{"type":"text"}]`, true},
		{"text_extra", `[{"type":"text","text":"a","extra":1}]`, true},
		{"json_missing_value", `[{"type":"json"}]`, true},
		{"media_missing_ref", `[{"type":"image","mime_type":"image/png"}]`, true},
		{"opaque_missing_data", `[{"type":"opaque","reason":"x","format":"f"}]`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := testUserEvent()
			ev.Content = json.RawMessage(tc.content)
			_, err := NormalizeEvent(session, testFence, ev, testNow)
			if tc.wantErr && !errors.Is(err, ErrInvalidEvent) {
				t.Fatalf("err = %v, want ErrInvalidEvent", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
		})
	}
	ev := testUserEvent()
	ev.Content = json.RawMessage(`[{"type":"text","text":"` + strings.Repeat("x", MaxInlineContentBytes) + `"}]`)
	if _, err := NormalizeEvent(session, testFence, ev, testNow); !errors.Is(err, ErrContentTooLarge) {
		t.Fatalf("oversize inline content err = %v", err)
	}
}

func TestMetadataOnlyAndE2EEPolicy(t *testing.T) {
	session := &Session{SessionID: "ses_e2ee", ContentMode: ContentModeMetadataOnly, E2EERoom: true, Status: StatusActive}
	ev := testUserEvent()
	ev.Content = nil
	ev.Omissions = []Omission{{Reason: "e2ee_metadata_only"}}
	got, err := NormalizeEvent(session, testFence, ev, testNow)
	if err != nil {
		t.Fatalf("metadata-only event: %v", err)
	}
	if string(got.Content) != "[]" || got.ContentBytes != 0 || got.Redaction.State != "metadata_only" {
		t.Errorf("metadata-only event = %+v", got)
	}
	if got.Visibility.Class != "e2ee_metadata" || !got.Visibility.E2EERoom {
		t.Errorf("metadata-only visibility = %+v", got.Visibility)
	}
	// Missing omissions is rejected.
	ev.Omissions = nil
	if _, err := NormalizeEvent(session, testFence, ev, testNow); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("missing omissions err = %v", err)
	}
	// Plaintext content is fail-closed.
	ev.Omissions = []Omission{{Reason: "e2ee_metadata_only"}}
	ev.Content = json.RawMessage(`[{"type":"text","text":"secret"}]`)
	if _, err := NormalizeEvent(session, testFence, ev, testNow); !errors.Is(err, ErrPlaintextNotAllowed) {
		t.Fatalf("plaintext content err = %v", err)
	}
	// A content_ref is also plaintext-bearing.
	ev.Content = nil
	ev.ContentRef = &BlobRef{ObjectKey: "k", SHA256: strings.Repeat("b", 64), SizeBytes: 5}
	if _, err := NormalizeEvent(session, testFence, ev, testNow); !errors.Is(err, ErrPlaintextNotAllowed) {
		t.Fatalf("content_ref err = %v", err)
	}
	// Plaintext hash is rejected for E2EE metadata-only.
	ev.ContentRef = nil
	ev.ContentSHA256 = strings.Repeat("c", 64)
	if _, err := NormalizeEvent(session, testFence, ev, testNow); !errors.Is(err, ErrPlaintextNotAllowed) {
		t.Fatalf("content_sha256 err = %v", err)
	}
}

func TestResolveContentModeDefaults(t *testing.T) {
	if mode, err := resolveContentMode(true, ""); err != nil || mode != ContentModeMetadataOnly {
		t.Fatalf("e2ee default = %q, %v", mode, err)
	}
	if mode, err := resolveContentMode(false, ""); err != nil || mode != ContentModePlaintext {
		t.Fatalf("plain default = %q, %v", mode, err)
	}
	if _, err := resolveContentMode(true, ContentModePlaintext); !errors.Is(err, ErrPlaintextNotAllowed) {
		t.Fatalf("e2ee plaintext err = %v", err)
	}
	if _, err := resolveContentMode(false, "weird"); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("bad mode err = %v", err)
	}
}

func TestVisibilityValidation(t *testing.T) {
	session := &Session{SessionID: "ses_e2ee", ContentMode: ContentModeMetadataOnly, E2EERoom: true, Status: StatusActive}
	ev := testUserEvent()
	ev.Content = nil
	ev.Omissions = []Omission{{Reason: "e2ee_metadata_only"}}
	ev.Visibility = &Visibility{Scope: "session", Class: "session", E2EERoom: true, ACLTags: []string{}}
	if _, err := NormalizeEvent(session, testFence, ev, testNow); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("session class on E2EE err = %v", err)
	}
	ev.Visibility = &Visibility{Scope: "session", Class: "e2ee_metadata", E2EERoom: false, ACLTags: []string{}}
	if _, err := NormalizeEvent(session, testFence, ev, testNow); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("e2ee_room mismatch err = %v", err)
	}
	ev.Visibility = &Visibility{Scope: "session", Class: "restricted", E2EERoom: true, ACLTags: []string{"custom"}}
	got, err := NormalizeEvent(session, testFence, ev, testNow)
	if err != nil {
		t.Fatalf("valid restricted visibility: %v", err)
	}
	if len(got.Visibility.ACLTags) != 1 || got.Visibility.ACLTags[0] != "custom" {
		t.Errorf("acl_tags = %v", got.Visibility.ACLTags)
	}
}
