package sess

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCanonicalJSONNumbers(t *testing.T) {
	cases := []struct{ in, want string }{
		{`{"n":1e21}`, `{"n":1e+21}`},
		{`{"n":1e-7}`, `{"n":1e-7}`},
		{`{"n":0.000001}`, `{"n":0.000001}`},
		{`{"n":1.0}`, `{"n":1}`},
		{`{"n":-0}`, `{"n":0}`},
		{`{"n":1234.5}`, `{"n":1234.5}`},
		{`{"n":-12.5}`, `{"n":-12.5}`},
		{`{"n":1e20}`, `{"n":100000000000000000000}`},
	}
	for _, tc := range cases {
		got, err := canonicalizeJSON([]byte(tc.in))
		if err != nil {
			t.Fatalf("canonicalizeJSON(%s): %v", tc.in, err)
		}
		if string(got) != tc.want {
			t.Errorf("canonicalizeJSON(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestCanonicalJSONSortingAndEscapes(t *testing.T) {
	got, err := canonicalJSON(map[string]any{"b": 1, "a": "x\n<&"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"a":"x\n<&","b":1}`; string(got) != want {
		t.Errorf("canonicalJSON = %q, want %q", got, want)
	}
	// JCS sorts keys by UTF-16 code units: U+10000 (D800 DC00) sorts before
	// U+E000 (E000), unlike UTF-8 byte order.
	astral := string(rune(0x10000))
	got, err = canonicalJSON(map[string]any{"\ue000": 2, astral: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"` + astral + `":1,"` + string(rune(0xe000)) + `":2}`
	if string(got) != want {
		t.Errorf("UTF-16 key order = %q, want %q", got, want)
	}
}

func TestBuildExportDeterministic(t *testing.T) {
	session := &Session{SessionID: "ses_export", ContentMode: ContentModePlaintext, RedactionState: "none"}
	e1 := Event{
		SchemaVersion: 1, SessionID: session.SessionID, Seq: 1, EventID: "e1",
		Kind: KindUser, Role: "user", Actor: Actor{Type: "human", ID: "h1"},
		Origin: Origin{Runtime: "dsh"}, Content: json.RawMessage(`[{"type":"json","value":{"z":1,"a":"汉字"}}]`),
		ContentBytes: 32, OccurredAt: "2026-12-14T22:00:00.000001Z", RecordedAt: "2026-12-14T22:00:00.000002Z",
		Visibility: Visibility{Scope: "session", Class: "session", ACLTags: []string{}},
		Redaction:  Redaction{State: "none"},
	}
	e2 := Event{
		SchemaVersion: 1, SessionID: session.SessionID, Seq: 2, EventID: "e2",
		Kind: KindAssistant, Role: "assistant", Actor: Actor{Type: "agent", ID: "w1"},
		Origin: Origin{Runtime: "dsh"}, Content: json.RawMessage(`[{"type":"text","text":"ok"}]`),
		ContentBytes: 8, RecordedAt: "2026-12-14T22:00:01.000000Z",
		Visibility: Visibility{Scope: "session", Class: "session", ACLTags: []string{"task_participants"}},
		Redaction:  Redaction{State: "none"},
	}
	gaps := []Gap{
		{StartSeq: 3, EndSeq: 4, Reason: "adapter_crash", DetectedBy: "adapter"},
		{StartSeq: 1, EndSeq: 2, Reason: "size_limit", DetectedBy: "service", Detail: json.RawMessage(`{"bytes":10}`)},
		{StartSeq: 9, EndSeq: 9, Reason: "outside", DetectedBy: "test"},
	}
	gen := time.Date(2026, 12, 14, 23, 0, 0, 0, time.UTC)
	first, err := BuildExport(session, []Event{e2, e1}, gaps, 1, 2, gen)
	if err != nil {
		t.Fatalf("BuildExport: %v", err)
	}
	// Different input order must produce byte-identical output.
	second, err := BuildExport(session, []Event{e1, e2}, gaps, 1, 2, gen)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.EventsJSONL, second.EventsJSONL) {
		t.Fatalf("events.jsonl changed with event order")
	}
	if !bytes.Equal(first.ManifestJSON, second.ManifestJSON) {
		t.Fatalf("manifest changed with event order")
	}
	lines := bytes.Split(bytes.TrimSuffix(first.EventsJSONL, []byte("\n")), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("line count = %d, want 2", len(lines))
	}
	for i, line := range lines {
		if !json.Valid(line) {
			t.Fatalf("line %d is not valid JSON", i)
		}
		var got struct {
			Seq int64 `json:"seq"`
		}
		if err := json.Unmarshal(line, &got); err != nil {
			t.Fatal(err)
		}
		if got.Seq != int64(i+1) {
			t.Errorf("line %d seq = %d, want %d", i, got.Seq, i+1)
		}
	}
	if first.Manifest.EventCount != 2 || first.Manifest.FromSeq != 1 || first.Manifest.ToSeq != 2 {
		t.Errorf("manifest range = %+v", first.Manifest)
	}
	if first.Manifest.EventsSHA256 != sha256Hex(first.EventsJSONL) {
		t.Errorf("events_sha256 does not match events.jsonl")
	}
	if len(first.Manifest.Files) != 1 || first.Manifest.Files[0].Path != "events.jsonl" ||
		first.Manifest.Files[0].SHA256 != first.Manifest.EventsSHA256 ||
		first.Manifest.Files[0].Bytes != int64(len(first.EventsJSONL)) {
		t.Errorf("manifest files = %+v", first.Manifest.Files)
	}
	if first.Manifest.Canonicalization != CanonicalizationJCS {
		t.Errorf("canonicalization = %q", first.Manifest.Canonicalization)
	}
	if len(first.Manifest.Gaps) != 1 || first.Manifest.Gaps[0].StartSeq != 1 || first.Manifest.Gaps[0].EndSeq != 2 {
		t.Errorf("filtered gaps = %+v", first.Manifest.Gaps)
	}
	if first.Manifest.GeneratedAt != "2026-12-14T23:00:00.000000Z" {
		t.Errorf("generated_at = %q", first.Manifest.GeneratedAt)
	}
	// generated_at is the only variable manifest field: events stay identical.
	third, err := BuildExport(session, []Event{e1, e2}, gaps, 1, 2, gen.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(third.EventsJSONL, first.EventsJSONL) {
		t.Errorf("events.jsonl depends on generated_at")
	}
	if bytes.Equal(third.ManifestJSON, first.ManifestJSON) {
		t.Errorf("manifest did not record the new generated_at")
	}
	// Manifest itself is canonical JSON.
	wantManifest, err := canonicalJSON(first.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wantManifest, first.ManifestJSON) {
		t.Errorf("manifest JSON is not canonical")
	}
	if strings.Contains(string(first.EventsJSONL), "generated_at") {
		t.Errorf("event line contains generated_at")
	}
}

func TestBuildExportEmptyAndMismatch(t *testing.T) {
	session := &Session{SessionID: "ses_empty", RedactionState: "metadata_only"}
	out, err := BuildExport(session, nil, nil, 0, 0, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.EventsJSONL) != 0 {
		t.Errorf("empty export jsonl = %q", out.EventsJSONL)
	}
	if out.Manifest.EventCount != 0 || out.Manifest.EventsSHA256 != sha256Hex(nil) {
		t.Errorf("empty manifest = %+v", out.Manifest)
	}
	if out.Manifest.Gaps == nil || out.Manifest.Files == nil {
		t.Errorf("manifest arrays must be present, got %+v", out.Manifest)
	}
	bad := Event{SessionID: "ses_other", Seq: 1, Content: json.RawMessage("[]")}
	if _, err := BuildExport(session, []Event{bad}, nil, 1, 1, testNow); err == nil {
		t.Fatal("mismatched session id accepted")
	}
}
