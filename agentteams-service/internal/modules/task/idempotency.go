package task

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/idem"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
)

// ErrIdempotencyConflict marks the same Idempotency-Key used with a
// different request payload (21 section 3.2: 409 idempotency_conflict).
var ErrIdempotencyConflict = errors.New("task: idempotency key reused with a different payload")

// ErrIdempotencyReplayUnavailable marks a replay whose first response was
// too large to capture and carries no resource reference (B13-8): the
// middleware answers 409 idempotency_replay_unavailable with Retry-After
// instead of failing with 500.
var ErrIdempotencyReplayUnavailable = errors.New("task: idempotency replay unavailable (no captured body and no resource reference)")

// responseCaptureLimit is the max first-response body captured for byte
// replay (B13-8). Past it the recording writer stops buffering, keeps
// streaming to the client, and the record is stored replayable=false with
// a resource reference for reference replay.
const responseCaptureLimit = 1 << 20

// replayUnavailableRetryAfter is the Retry-After hint for
// idempotency_replay_unavailable: the record TTL is 24h; the hint only says
// "wait, do not hammer".
const replayUnavailableRetryAfter = "30"

// idempotent wraps a mutating task handler with the Idempotency-Key
// semantics: the first successful response is replayed for the same call,
// a different payload under the same key conflicts, and the record expires
// after 24h (ops.idempotency_keys). Without a key (or ops pool) it is a
// passthrough.
//
// B13-8: a request body over the 1MiB limit is 413 request_too_large
// (problem+json carrying the limit), and an oversized first response never
// fails the request — it degrades to reference replay.
func (h *Handler) idempotent(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if key == "" || h.Store.Ops == nil {
			next(w, r)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, DefaultBodyLimit+1))
		if err != nil {
			writeTaskError(w, invalidRequest("task: invalid request body"))
			return
		}
		if len(raw) > DefaultBodyLimit {
			writeTaskError(w, requestTooLarge(DefaultBodyLimit))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		caller := CallerFromRequest(r)
		principal := "task:" + caller.ActorType + ":" + caller.ActorID
		hash := requestHash(r.Method, r.URL.Path, raw)
		store := idem.NewSQLStore(h.Store.Ops)
		rec, err := store.Get(r.Context(), principal, key)
		if err == nil {
			if rec.RequestHash != hash {
				writeTaskError(w, ErrIdempotencyConflict)
				return
			}
			w.Header().Set("Idempotent-Replayed", "true")
			switch {
			case rec.Replayable:
				// Byte replay: the full first response was captured.
				if rec.Status != 0 {
					w.WriteHeader(rec.Status)
				}
				if len(rec.Body) > 0 {
					_, _ = w.Write(rec.Body)
				}
			case rec.ResourceRef != "":
				// Reference replay (B13-8): the first response was over the
				// capture limit; replay the effect, not the bytes.
				writeJSON(w, http.StatusOK, map[string]any{
					"replayed":        true,
					"resource_ref":    rec.ResourceRef,
					"original_status": rec.Status,
					"response_hash":   rec.ResponseHash,
				})
			default:
				// No body and no reference: never 500 — tell the client to
				// wait and check the resource directly.
				w.Header().Set("Retry-After", replayUnavailableRetryAfter)
				writeTaskError(w, ErrIdempotencyReplayUnavailable)
			}
			return
		}
		if !errors.Is(err, resources.ErrIdemMiss) {
			writeTaskError(w, err)
			return
		}
		recW := newRecordingWriter(w)
		next(recW, r)
		if recW.status >= 200 && recW.status < 300 {
			_ = store.Put(r.Context(), principal, key, resources.IdemPut{
				RequestHash:  hash,
				WorkerName:   "task",
				Status:       recW.status,
				Body:         recW.captured(),
				Replayable:   recW.replayable,
				ResourceRef:  resourceRef(r, recW.captured()),
				ResponseHash: recW.ResponseHash(),
				TTL:          24 * time.Hour,
			})
		}
	}
}

// resourceRef derives the replay reference: the task (or resource) id from
// the route when present, else the "id" of the captured first response
// (create routes). Empty when neither is known.
func resourceRef(r *http.Request, body []byte) string {
	if id := r.PathValue("id"); id != "" {
		return id
	}
	if id := r.PathValue("uid"); id != "" {
		return id
	}
	if id := r.PathValue("cid"); id != "" {
		return id
	}
	if len(body) > 0 {
		var v struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(body, &v) == nil && v.ID != "" {
			return v.ID
		}
	}
	return ""
}

// requestHash is the canonical binding of method + path + body used to
// detect a same-key/different-payload conflict (21 §3.2). The formula is
// frozen: pre-B13-8 records must still compare equal on replay.
func requestHash(method, path string, body []byte) string {
	sum := sha256.Sum256(append([]byte(method+"\n"+path+"\n"), body...))
	return hex.EncodeToString(sum[:])
}

// recordingWriter captures the first response for idempotent replay. Per
// B13-8 its Write never fails the request on capture: past
// responseCaptureLimit it stops buffering (replayable=false) but keeps
// streaming to the client; the full body is still hashed for the record's
// response_hash.
type recordingWriter struct {
	http.ResponseWriter
	status     int
	wroteHead  bool
	replayable bool
	body       bytes.Buffer
	sum        hash.Hash
}

func newRecordingWriter(w http.ResponseWriter) *recordingWriter {
	return &recordingWriter{ResponseWriter: w, status: http.StatusOK, replayable: true, sum: sha256.New()}
}

func (w *recordingWriter) WriteHeader(status int) {
	if w.wroteHead {
		return
	}
	w.wroteHead = true
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	if !w.wroteHead {
		w.wroteHead = true
		w.status = http.StatusOK
		w.ResponseWriter.WriteHeader(http.StatusOK)
	}
	w.sum.Write(p) // hash the full body for response_hash
	if w.replayable {
		if w.body.Len()+len(p) > responseCaptureLimit {
			// Over the capture limit: stop buffering, keep streaming.
			w.replayable = false
		} else {
			w.body.Write(p)
		}
	}
	return w.ResponseWriter.Write(p)
}

// captured returns the buffered body, or nil once capture stopped.
func (w *recordingWriter) captured() []byte {
	if !w.replayable {
		return nil
	}
	return w.body.Bytes()
}

// ResponseHash is the sha256 hex of the full first response body.
func (w *recordingWriter) ResponseHash() string { return hex.EncodeToString(w.sum.Sum(nil)) }
