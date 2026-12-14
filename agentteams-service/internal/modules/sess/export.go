package sess

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

const CanonicalizationJCS = "RFC8785"

// ManifestFile describes one file in the export artifact set.
type ManifestFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// ManifestGap is one explicit gap in the exported range.
type ManifestGap struct {
	StartSeq   int64           `json:"start_seq"`
	EndSeq     int64           `json:"end_seq"`
	Reason     string          `json:"reason"`
	DetectedBy string          `json:"detected_by"`
	Detail     json.RawMessage `json:"detail,omitempty"`
	ResolvedAt string          `json:"resolved_at,omitempty"`
}

// Manifest is the deterministic export manifest. generated_at is the only
// intentionally variable field and never participates in events_sha256.
type Manifest struct {
	SchemaVersion    int            `json:"schema_version"`
	SessionID        string         `json:"session_id"`
	FromSeq          int64          `json:"from_seq"`
	ToSeq            int64          `json:"to_seq"`
	EventCount       int            `json:"event_count"`
	EventsSHA256     string         `json:"events_sha256"`
	Gaps             []ManifestGap  `json:"gaps"`
	Files            []ManifestFile `json:"files"`
	RedactionPolicy  string         `json:"redaction_policy"`
	Canonicalization string         `json:"canonicalization"`
	GeneratedAt      string         `json:"generated_at"`
}

// BuildExport renders events as canonical JSONL (seq asc, one JCS object per
// line, trailing LF) and a canonical manifest. It is pure: the same inputs
// always produce byte-identical events.jsonl. Events are sorted by seq so a
// shuffled input cannot change the output.
func BuildExport(session *Session, events []Event, gaps []Gap, fromSeq, toSeq int64, generatedAt time.Time) (ExportResult, error) {
	if session == nil {
		return ExportResult{}, fmt.Errorf("%w: nil session", ErrInvalidSession)
	}
	ordered := append([]Event(nil), events...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })
	var jsonl bytes.Buffer
	for i := range ordered {
		e := ordered[i]
		if e.SessionID == "" {
			e.SessionID = session.SessionID
		}
		if e.SessionID != session.SessionID {
			return ExportResult{}, fmt.Errorf("%w: event session_id does not match export", ErrInvalidEvent)
		}
		if e.SchemaVersion == 0 {
			e.SchemaVersion = SchemaVersion
		}
		if e.Content == nil {
			e.Content = json.RawMessage("[]")
		}
		if e.Visibility.ACLTags == nil {
			e.Visibility.ACLTags = []string{}
		}
		line, err := canonicalJSON(e)
		if err != nil {
			return ExportResult{}, fmt.Errorf("sess: canonical event seq %d: %w", e.Seq, err)
		}
		jsonl.Write(line)
		jsonl.WriteByte('\n')
	}
	body := jsonl.Bytes()
	eventsSHA := sha256Hex(body)

	manifestGaps := make([]ManifestGap, 0, len(gaps))
	for _, g := range gaps {
		if !(fromSeq == 0 && toSeq == 0) && (g.EndSeq < fromSeq || g.StartSeq > toSeq) {
			continue
		}
		manifestGaps = append(manifestGaps, ManifestGap{
			StartSeq: g.StartSeq, EndSeq: g.EndSeq, Reason: g.Reason,
			DetectedBy: g.DetectedBy, Detail: g.Detail, ResolvedAt: g.ResolvedAt,
		})
	}
	sort.SliceStable(manifestGaps, func(i, j int) bool {
		if manifestGaps[i].StartSeq != manifestGaps[j].StartSeq {
			return manifestGaps[i].StartSeq < manifestGaps[j].StartSeq
		}
		if manifestGaps[i].EndSeq != manifestGaps[j].EndSeq {
			return manifestGaps[i].EndSeq < manifestGaps[j].EndSeq
		}
		return manifestGaps[i].Reason < manifestGaps[j].Reason
	})

	manifest := Manifest{
		SchemaVersion: SchemaVersion,
		SessionID:     session.SessionID,
		FromSeq:       fromSeq,
		ToSeq:         toSeq,
		EventCount:    len(ordered),
		EventsSHA256:  eventsSHA,
		Gaps:          manifestGaps,
		Files: []ManifestFile{{
			Path: "events.jsonl", SHA256: eventsSHA, Bytes: int64(len(body)),
		}},
		RedactionPolicy:  session.RedactionState,
		Canonicalization: CanonicalizationJCS,
		GeneratedAt:      formatTime(generatedAt),
	}
	manifestJSON, err := canonicalJSON(manifest)
	if err != nil {
		return ExportResult{}, fmt.Errorf("sess: canonical manifest: %w", err)
	}
	return ExportResult{EventsJSONL: body, ManifestJSON: manifestJSON, Manifest: manifest}, nil
}
