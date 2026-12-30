package service

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

var (
	ErrWorkerStateConflict = errors.New("worker runtime state changed")
	ErrWorkerStateInvalid  = errors.New("invalid worker runtime state")
	workerStateName        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	// Task recovery returns the team's storage name, which can be a localized
	// display name. Worker and Task IDs still use the ASCII resource format.
	workerTeamStorageName = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}\p{M}._-]*( [\p{L}\p{N}\p{M}._-]+)*$`)
)

// WorkerStart is supplied by the Controller after verifying the actual backend
// instance. A process claim alone is not evidence that an old process stopped.
type WorkerStart struct {
	InstanceID string `json:"instance_id"`
	ProcessID  string `json:"process_id"`
	Runtime    string `json:"runtime"`
}

type WorkerMatrixConsumer struct {
	Runtime   string `json:"runtime"`
	Account   string `json:"account"`
	Device    string `json:"device,omitempty"`
	Format    string `json:"format"`
	Token     string `json:"token"`
	FromToken string `json:"from_token,omitempty"`
}

type WorkerMatrixRoom struct {
	Through  string                     `json:"through"`
	Gaps     []string                   `json:"gaps,omitempty"`
	Backfill map[string]WorkerMatrixGap `json:"backfill,omitempty"`
}

type WorkerMatrixGap struct {
	FromToken string `json:"from_token"`
	Until     string `json:"until"`
	Before    string `json:"before"`
	Boundary  bool   `json:"boundary,omitempty"`
	Scanned   int    `json:"scanned,omitempty"`
	Deadline  string `json:"deadline,omitempty"`
	Degraded  string `json:"degraded,omitempty"`
}

// BlocksDispatch reports recoverable gaps only. Legacy records that have no
// paging bounds or already reached an inaccessible boundary cannot be recovered
// automatically, but remain visible in the room's history state.
func (r WorkerMatrixRoom) BlocksDispatch() bool {
	for _, id := range r.Gaps {
		if gap, ok := r.Backfill[id]; ok && gap.blocksDispatch() {
			return true
		}
	}
	return false
}

func (g WorkerMatrixGap) blocksDispatch() bool {
	return g.FromToken != "" && !g.Boundary && g.Degraded == ""
}

// Inputs are the decoded /messages dir=b chunk, in server return order.
type WorkerMatrixBackfill struct {
	RoomID    string              `json:"room_id"`
	GapID     string              `json:"gap_id"`
	FromToken string              `json:"from_token"`
	NextToken string              `json:"next_token"`
	Scanned   *int                `json:"scanned,omitempty"`
	Degraded  string              `json:"degraded,omitempty"`
	Inputs    []WorkerMatrixInput `json:"inputs"`
}

type WorkerMatrixState struct {
	SchemaVersion int                             `json:"schema_version"`
	Kind          string                          `json:"kind"`
	MemberPrefix  string                          `json:"member_prefix"`
	ActiveStart   WorkerStart                     `json:"active_start"`
	Pending       []string                        `json:"pending"`
	GroupControls []string                        `json:"group_controls,omitempty"`
	Consumers     map[string]WorkerMatrixConsumer `json:"consumers"`
	Rooms         map[string]WorkerMatrixRoom     `json:"rooms"`
}

// refreshGapDeadlines upgrades legacy active gaps exactly once. Ingest and
// Start run this under their Worker state CAS so restarting cannot extend the
// deadline and a new batch need not wait for a stale paginator to report it.
func (state *WorkerMatrixState) refreshGapDeadlines(now time.Time) {
	for _, room := range state.Rooms {
		for _, id := range room.Gaps {
			gap, ok := room.Backfill[id]
			if !ok || !gap.blocksDispatch() {
				continue
			}
			if gap.Deadline == "" {
				gap.Deadline = now.UTC().Add(workerMatrixBackfillTimeout).Format(time.RFC3339Nano)
			} else if deadline, err := time.Parse(time.RFC3339Nano, gap.Deadline); err == nil && !now.Before(deadline) {
				gap.Degraded = "timeout"
			}
			room.Backfill[id] = gap
		}
	}
}

type WorkerMatrixContent struct {
	Sender         string         `json:"sender"`
	Type           string         `json:"type"`
	OriginServerTS int64          `json:"origin_server_ts"`
	Content        map[string]any `json:"content"`
}

type WorkerMatrixWork struct {
	Kind         string `json:"kind"`
	TeamID       string `json:"team_id,omitempty"`
	TaskID       string `json:"task_id,omitempty"`
	LeaderIntake bool   `json:"leader_intake,omitempty"`
}

type WorkerMatrixNativeCommit struct {
	Runtime      string      `json:"runtime"`
	Start        WorkerStart `json:"start"`
	NativeRef    string      `json:"native_ref"`
	NativeDigest string      `json:"native_digest"`
	SavedAt      string      `json:"saved_at"`
}

// WorkerMatrixInput is immutable accepted input, not execution completion or a
// native read receipt. Task work references authority instead of copying it.
type WorkerMatrixInput struct {
	SchemaVersion int                       `json:"schema_version"`
	Kind          string                    `json:"kind"`
	MemberPrefix  string                    `json:"member_prefix"`
	RoomID        string                    `json:"room_id"`
	EventID       string                    `json:"event_id"`
	Input         WorkerMatrixContent       `json:"input"`
	InputState    string                    `json:"input_state"`
	Intent        string                    `json:"intent"`
	PromotedFor   string                    `json:"promoted_for,omitempty"`
	Work          *WorkerMatrixWork         `json:"work,omitempty"`
	NativeCommit  *WorkerMatrixNativeCommit `json:"native_commit,omitempty"`
	Execution     json.RawMessage           `json:"execution,omitempty"`
	ContentDigest string                    `json:"retired_content_sha256,omitempty"`
	BodyDigest    string                    `json:"retired_body_sha256,omitempty"`
}

const GroupControlEvent = "com.agentteams.group_control"

type WorkerMatrixGroupControl struct {
	TaskID string      `json:"task_id,omitempty"`
	TeamID string      `json:"team_id,omitempty"`
	Owner  WorkerStart `json:"owner"`
	Status string      `json:"status"`
	Reason string      `json:"reason,omitempty"`
	Acked  bool        `json:"acked,omitempty"`
}

func (input *WorkerMatrixInput) DirectExecutionControl() map[string]any {
	if input.Intent == "control" && input.Input.Type == "m.room.message" {
		control, _ := input.Input.Content["com.agentteams.control"].(map[string]any)
		return control
	}
	return nil
}

func (input *WorkerMatrixInput) needsControlRecovery() bool {
	return input.Intent == "control" &&
		(input.Input.Type == GroupControlEvent || input.DirectExecutionControl()["action"] == "steer")
}

// WorkerMatrixStore commits the cursor and pending index only after all input
// objects are durable. HTTP ownership/policy validation belongs to the caller;
// this store never accepts a caller-selected object-storage prefix.
type WorkerMatrixStore struct {
	Storage oss.StorageClient
}

func workerMatrixPrefix(name string) (string, error) {
	if !workerStateName.MatchString(name) {
		return "", fmt.Errorf("%w: Worker storage identity", ErrWorkerStateInvalid)
	}
	return "agents/" + name, nil
}

// Hashes follow the shared UTF-8 compact JSON-array identity contract. Keeping
// this in the common layer avoids native SDK filename/escaping conventions.
func workerMatrixIdentity(parts ...string) string {
	var b bytes.Buffer
	b.WriteByte('[')
	for i, part := range parts {
		if i != 0 {
			b.WriteByte(',')
		}
		b.WriteByte('"')
		for _, r := range part {
			switch r {
			case '"', '\\':
				b.WriteByte('\\')
				b.WriteRune(r)
			case '\b', '\f', '\n', '\r', '\t':
				b.WriteByte('\\')
				b.WriteByte(map[rune]byte{'\b': 'b', '\f': 'f', '\n': 'n', '\r': 'r', '\t': 't'}[r])
			default:
				if r < 0x20 {
					fmt.Fprintf(&b, `\u%04x`, r)
				} else {
					b.WriteRune(r)
				}
			}
		}
		b.WriteByte('"')
	}
	b.WriteByte(']')
	sum := sha256.Sum256(b.Bytes())
	return hex.EncodeToString(sum[:])
}

func WorkerMatrixEventKey(room, event string) string {
	return workerMatrixIdentity(room, event)
}

func (input *WorkerMatrixInput) ResultPrefix() string {
	return input.MemberPrefix + "/runtime/matrix/results/" + WorkerMatrixEventKey(input.RoomID, input.EventID) + "/"
}

func WorkerTaskSessionKey(memberPrefix, team, task string) string {
	return workerMatrixIdentity(memberPrefix, "task", team, task)
}

func WorkerMessageSessionKey(memberPrefix, room, event string) string {
	return workerMatrixIdentity(memberPrefix, "message", room, event)
}

func WorkerMatrixConsumerKey(consumer WorkerMatrixConsumer) string {
	return workerMatrixIdentity(consumer.Runtime, consumer.Account, consumer.Device, consumer.Format)
}

func workerMatrixETag(data []byte) string {
	// Same single-part JSON-object ETag used by existing Task conditional commits.
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func (s *WorkerMatrixStore) Load(ctx context.Context, name string) (*WorkerMatrixState, string, error) {
	prefix, err := workerMatrixPrefix(name)
	if err != nil {
		return nil, "", err
	}
	state := &WorkerMatrixState{SchemaVersion: 1, Kind: "WorkerMatrixState", MemberPrefix: prefix,
		Pending: []string{}, Consumers: map[string]WorkerMatrixConsumer{}, Rooms: map[string]WorkerMatrixRoom{}}
	data, err := s.Storage.GetObject(ctx, prefix+"/runtime/matrix/state.json")
	if errors.Is(err, os.ErrNotExist) {
		return state, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if !json.Valid(data) || decoder.Decode(state) != nil || state.SchemaVersion != 1 || state.Kind != "WorkerMatrixState" || state.MemberPrefix != prefix || state.ActiveStart.InstanceID == "" || state.ActiveStart.ProcessID == "" || !backend.ValidProcessRuntime(state.ActiveStart.Runtime) || state.Pending == nil || state.Consumers == nil || state.Rooms == nil {
		return nil, "", fmt.Errorf("%w: unsupported or foreign Matrix record", ErrWorkerStateInvalid)
	}
	return state, workerMatrixETag(data), nil
}

func (s *WorkerMatrixStore) commit(ctx context.Context, state *WorkerMatrixState, etag string) (*WorkerMatrixState, string, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return nil, "", err
	}
	key := state.MemberPrefix + "/runtime/matrix/state.json"
	if err := putWorkerRuntimeJSON(ctx, s.Storage, key, data, etag); err != nil {
		return nil, "", err
	}
	return state, workerMatrixETag(data), nil
}

func putWorkerRuntimeJSON(ctx context.Context, storage oss.StorageClient, key string, data []byte, etag string) error {
	var err error
	if etag == "" {
		err = storage.PutObjectIfAbsent(ctx, key, data)
	} else if strict, ok := storage.(interface {
		PutObjectIfMatchStrict(context.Context, string, []byte, string) error
	}); ok {
		err = strict.PutObjectIfMatchStrict(ctx, key, data, etag)
	} else {
		err = oss.ErrConditionalUnsupported
	}
	if errors.Is(err, oss.ErrPreconditionFailed) {
		return ErrWorkerStateConflict
	}
	return err
}

func (s *WorkerMatrixStore) Start(ctx context.Context, name string, start WorkerStart, expected string) (*WorkerMatrixState, string, error) {
	if start.InstanceID == "" || start.ProcessID == "" || !backend.ValidProcessRuntime(start.Runtime) {
		return nil, "", fmt.Errorf("%w: verified startup identity required", ErrWorkerStateInvalid)
	}
	state, etag, err := s.Load(ctx, name)
	if err != nil {
		return nil, "", err
	}
	if etag != expected || (state.ActiveStart.InstanceID == start.InstanceID && state.ActiveStart != start) {
		return nil, "", ErrWorkerStateConflict
	}
	state.ActiveStart = start
	state.refreshGapDeadlines(time.Now())
	// A committed receipt can outlive a failed Retire index write. Use the
	// same terminal check here, even if there is no later history sweep.
	for range min(len(state.Pending), workerMatrixHistoryPage) {
		key := state.Pending[0]
		input, err := s.Input(ctx, name, key)
		if err != nil || state.backfillAnchor(key) {
			break
		}
		if pending, err := input.NeedsPending(); err != nil || pending {
			break
		}
		state.Pending = state.Pending[1:]
		state.GroupControls = slices.DeleteFunc(state.GroupControls, func(k string) bool { return k == key })
	}
	return s.commit(ctx, state, etag)
}

func (s *WorkerMatrixStore) Input(ctx context.Context, name, eventKey string) (*WorkerMatrixInput, error) {
	input, _, err := s.InputSnapshot(ctx, name, eventKey)
	return input, err
}

func (s *WorkerMatrixStore) InputSnapshot(ctx context.Context, name, eventKey string) (*WorkerMatrixInput, string, error) {
	prefix, err := workerMatrixPrefix(name)
	if err != nil {
		return nil, "", err
	}
	keyBytes, err := hex.DecodeString(eventKey)
	if err != nil || len(keyBytes) != sha256.Size || eventKey != strings.ToLower(eventKey) {
		return nil, "", fmt.Errorf("%w: event identity", ErrWorkerStateInvalid)
	}
	data, err := s.Storage.GetObject(ctx, prefix+"/runtime/matrix/events/"+eventKey+".json")
	if err != nil {
		return nil, "", err
	}
	var input WorkerMatrixInput
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if !json.Valid(data) || decoder.Decode(&input) != nil || input.SchemaVersion != 1 || input.Kind != "WorkerMatrixEvent" || input.MemberPrefix != prefix || WorkerMatrixEventKey(input.RoomID, input.EventID) != eventKey {
		return nil, "", fmt.Errorf("%w: unsupported or foreign Matrix input", ErrWorkerStateInvalid)
	}
	return &input, workerMatrixETag(data), nil
}

func sameWorkerMatrixInput(a, b WorkerMatrixInput) bool {
	// Redelivery must retain newer execution and native-commit evidence. Only
	// immutable accepted input and its work identity participate in comparison.
	a.InputState, b.InputState = "received", "received"
	a.NativeCommit, b.NativeCommit = nil, nil
	a.Execution, b.Execution = nil, nil
	if a.PromotedFor != "" && b.Intent == "control" && b.Work == nil {
		// Matrix can replay the original control after it has been queued.
		a.Intent, a.Work = "control", nil
	}
	a.PromotedFor = ""
	if a.ContentDigest != "" {
		content, err := json.Marshal(b.Input.Content)
		if err != nil || a.ContentDigest != matrixPayloadDigest(content) {
			return false
		}
		a.Input.Content, b.Input.Content = nil, nil
		a.ContentDigest, a.BodyDigest = "", ""
	}
	x, err := json.Marshal(a)
	y, otherErr := json.Marshal(b)
	return err == nil && otherErr == nil && bytes.Equal(x, y)
}

func matrixPayloadDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (input *WorkerMatrixInput) MatchesBody(body string) bool {
	if input.BodyDigest != "" {
		return input.BodyDigest == matrixPayloadDigest([]byte(body))
	}
	return input.Input.Content["body"] == body
}

// DigestReceiptID matches the coordination pointer to the durable native
// session that accepted it. This settles only the inbox notification. It
// does not acknowledge a digest delivery, a Task, or an execution control.
func (input *WorkerMatrixInput) DigestReceiptID() string {
	if input.Intent != "control" || input.Work != nil || (len(input.Execution) != 0 && string(input.Execution) != "null") ||
		input.InputState != "native_committed" || input.NativeCommit == nil ||
		input.Input.Type == GroupControlEvent || input.DirectExecutionControl() != nil {
		return ""
	}
	packet, _ := input.Input.Content["org.agentteams.coordination"].(map[string]any)
	meta, _ := packet["channel_meta"].(map[string]any)
	event, _ := meta["teamharness_coordination"].(map[string]any)
	id, _ := event["id"].(string)
	if id == "" || event["kind"] != "assistant_digest" || input.NativeCommit.NativeRef != "coordination-assistant:"+id {
		return ""
	}
	return id
}

// NeedsPending reports whether this input still needs inbox recovery. A stale
// queue entry alone does not prove its message is still running.
func (input *WorkerMatrixInput) NeedsPending() (bool, error) {
	if input.DigestReceiptID() != "" {
		return false, nil
	}
	if input.Intent == "control" && (input.Input.Type == GroupControlEvent || input.DirectExecutionControl() != nil) && len(input.Execution) != 0 {
		var control WorkerMatrixGroupControl
		if err := json.Unmarshal(input.Execution, &control); err != nil {
			return false, fmt.Errorf("%w: unreadable group control: %v", ErrWorkerStateInvalid, err)
		}
		return !control.Acked, nil
	}
	if input.Intent == "context" && input.Work == nil {
		return input.InputState != "native_committed" || input.NativeCommit == nil, nil
	}
	if input.Intent != "message" || (input.Work != nil && input.Work.Kind != "message") || len(input.Execution) == 0 {
		return true, nil
	}
	// Match message execution retirement. A native receipt alone does not
	// settle ordinary work, including verification and delivery-only recovery.
	var execution struct {
		State      string `json:"state"`
		Checkpoint struct {
			Delivery string `json:"delivery"`
		} `json:"checkpoint"`
	}
	if err := json.Unmarshal(input.Execution, &execution); err != nil {
		return false, fmt.Errorf("%w: unreadable Matrix execution: %v", ErrWorkerStateInvalid, err)
	}
	return execution.State != "cancelled" && execution.State != "completed" && execution.State != "failed" && execution.Checkpoint.Delivery != "delivered", nil
}

// persistInputs is shared by incremental sync and backwards pagination. Both
// publish their index/cursor only after immutable inputs are durable and readable.
// An empty key marks an input retained for coverage with no pending work.
func (s *WorkerMatrixStore) persistInputs(ctx context.Context, name string, state *WorkerMatrixState, inputs []WorkerMatrixInput) ([]string, error) {
	keys := make([]string, len(inputs))
	for i, input := range inputs {
		if !strings.HasPrefix(input.RoomID, "!") || !strings.HasPrefix(input.EventID, "$") || !strings.HasPrefix(input.Input.Sender, "@") || input.Input.Type == "" || input.Input.Content == nil || !slices.Contains([]string{"context", "message", "task_notification", "control"}, input.Intent) {
			return nil, fmt.Errorf("%w: complete accepted Matrix input required", ErrWorkerStateInvalid)
		}
		if (input.MemberPrefix != "" && input.MemberPrefix != state.MemberPrefix) || (input.SchemaVersion != 0 && input.SchemaVersion != 1) || (input.InputState != "" && input.InputState != "received") || input.NativeCommit != nil || input.Execution != nil || input.PromotedFor != "" || input.ContentDigest != "" || input.BodyDigest != "" {
			return nil, fmt.Errorf("%w: input scope/version or forged native receipt", ErrWorkerStateInvalid)
		}
		if input.Work != nil && ((input.Work.Kind != "task" && input.Work.Kind != "message") || (input.Work.Kind == "task" && (!workerTeamStorageName.MatchString(input.Work.TeamID) || !workerStateName.MatchString(input.Work.TaskID)))) {
			return nil, fmt.Errorf("%w: work identity", ErrWorkerStateInvalid)
		}
		if input.Work != nil && input.Work.LeaderIntake && (input.Work.Kind != "message" || input.Intent != "message" || input.Input.Type != "m.room.message") {
			return nil, fmt.Errorf("%w: Leader intake must be ordinary Matrix message work", ErrWorkerStateInvalid)
		}
		input.SchemaVersion, input.Kind, input.MemberPrefix, input.InputState = 1, "WorkerMatrixEvent", state.MemberPrefix, "received"
		data, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		eventKey := WorkerMatrixEventKey(input.RoomID, input.EventID)
		key := state.MemberPrefix + "/runtime/matrix/events/" + eventKey + ".json"
		if err = s.Storage.PutObjectIfAbsent(ctx, key, data); err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
			return nil, err
		}
		// Verify persistence before publishing a cursor that covers this input.
		stored, err := s.Input(ctx, name, eventKey)
		if err != nil {
			return nil, fmt.Errorf("input persistence could not be verified: %w", errors.Join(err, oss.ErrStorageUnavailable))
		}
		if !sameWorkerMatrixInput(*stored, input) {
			return nil, fmt.Errorf("%w: immutable Matrix input changed", ErrWorkerStateConflict)
		}
		pending, err := stored.NeedsPending()
		if err != nil {
			return nil, err
		}
		if pending {
			keys[i] = eventKey
		}
	}
	return keys, nil
}

func (s *WorkerMatrixStore) Ingest(ctx context.Context, name string, start WorkerStart, expected string, consumer WorkerMatrixConsumer, inputs []WorkerMatrixInput, rooms map[string]WorkerMatrixRoom) (*WorkerMatrixState, string, error) {
	return s.IngestWithQuarantine(ctx, name, start, expected, consumer, inputs, rooms, nil)
}

// IngestWithQuarantine advances a native cursor only after all accepted input
// and any deterministic quarantine evidence are durably stored.
func (s *WorkerMatrixStore) IngestWithQuarantine(ctx context.Context, name string, start WorkerStart, expected string, consumer WorkerMatrixConsumer, inputs []WorkerMatrixInput, rooms map[string]WorkerMatrixRoom, quarantine []WorkerMatrixQuarantine) (*WorkerMatrixState, string, error) {
	state, etag, err := s.Load(ctx, name)
	if err != nil {
		return nil, "", err
	}
	if expected == "" || etag != expected || state.ActiveStart != start {
		return nil, "", ErrWorkerStateConflict
	}
	hasCursor := consumer != (WorkerMatrixConsumer{})
	if hasCursor && (consumer.Runtime != start.Runtime || !strings.HasPrefix(consumer.Account, "@") || consumer.Format == "" || consumer.Token == "") {
		return nil, "", fmt.Errorf("%w: native consumer identity required", ErrWorkerStateInvalid)
	}
	if len(quarantine) != 0 && (!hasCursor || consumer.Device == "") {
		return nil, "", fmt.Errorf("%w: quarantine requires a device-bound native Matrix consumer", ErrWorkerStateInvalid)
	}
	if err := validateMatrixQuarantine(inputs, quarantine); err != nil {
		return nil, "", err
	}
	consumerKey := WorkerMatrixConsumerKey(consumer)
	if previous, exists := state.Consumers[consumerKey]; hasCursor && exists && consumer.FromToken != previous.Token {
		return nil, "", fmt.Errorf("%w: native sync started from an older cursor", ErrWorkerStateConflict)
	}
	consumer.FromToken = "" // Request precondition, not another persisted cursor.
	now := time.Now()
	state.refreshGapDeadlines(now)
	keys, err := s.persistInputs(ctx, name, state, inputs)
	if err != nil {
		return nil, "", err
	}
	for i, key := range keys {
		if key != "" && !slices.Contains(state.Pending, key) {
			state.Pending = append(state.Pending, key)
			if inputs[i].needsControlRecovery() {
				state.GroupControls = append(state.GroupControls, key)
			}
			if inputs[i].Intent == "control" && inputs[i].Input.Type == GroupControlEvent {
				continue // Control events cannot anchor a native-history gap.
			}
			// A filtered limited window has no right-hand queue anchor until
			// the next accepted input arrives in its room.
			room := state.Rooms[inputs[i].RoomID]
			for id, gap := range room.Backfill {
				if gap.blocksDispatch() && gap.Before == "" {
					gap.Before = key
					room.Backfill[id] = gap
				}
			}
		}
	}
	for roomID, room := range rooms {
		if len(room.Backfill) != 0 {
			return nil, "", fmt.Errorf("%w: backfill bounds are Controller-owned", ErrWorkerStateInvalid)
		}
		previous := state.Rooms[roomID]
		room.Backfill = maps.Clone(previous.Backfill)
		if room.Backfill == nil {
			room.Backfill = map[string]WorkerMatrixGap{}
		}
		requestedGaps := room.Gaps
		// Preserve the chronology of existing gaps when a native consumer
		// reports only a new gap, including consecutive filtered windows.
		room.Gaps = slices.Clone(previous.Gaps)
		first := ""
		hasInput := false
		for i, input := range inputs {
			if input.RoomID == roomID {
				hasInput = true
				if keys[i] == "" {
					continue
				}
				first = keys[i]
				break
			}
		}
		filtered := hasCursor && !hasInput && room.Through == previous.Through && len(requestedGaps) > 0 && strings.HasPrefix(roomID, "!")
		if !filtered {
			input, err := s.Input(ctx, name, WorkerMatrixEventKey(roomID, room.Through))
			if err != nil {
				return nil, "", fmt.Errorf("%w: room anchor must reference retained input: %v", ErrWorkerStateInvalid, err)
			}
			if input.RoomID != roomID {
				return nil, "", fmt.Errorf("%w: room anchor scope", ErrWorkerStateInvalid)
			}
		}
		for _, id := range requestedGaps {
			if id == "" {
				return nil, "", fmt.Errorf("%w: gap pagination token required", ErrWorkerStateInvalid)
			}
			if slices.Contains(room.Gaps, id) {
				continue // Preserve legacy holes without inventing missing bounds.
			}
			overlaps := slices.ContainsFunc(inputs, func(input WorkerMatrixInput) bool {
				return input.RoomID == roomID && previous.Through != "" && input.EventID == previous.Through
			})
			if overlaps {
				continue // This actual timeline already reconnects the old anchor.
			}
			if !hasInput && !filtered {
				return nil, "", fmt.Errorf("%w: limited timeline inputs required", ErrWorkerStateInvalid)
			}
			room.Backfill[id] = WorkerMatrixGap{
				FromToken: id, Until: previous.Through, Before: first,
				Deadline: now.UTC().Add(workerMatrixBackfillTimeout).Format(time.RFC3339Nano),
			}
			room.Gaps = append(room.Gaps, id)
		}
		state.Rooms[roomID] = room
	}
	if len(quarantine) > 0 {
		if err := s.persistMatrixQuarantine(ctx, name, quarantine); err != nil {
			return nil, "", err
		}
	}
	// Preserve the native batch's accepted order. Event hashes are identities,
	// not a conversation ordering; redelivery must not reshuffle queued work.
	if hasCursor {
		state.Consumers[consumerKey] = consumer
	}
	// Start() changes this same object, fencing commits already in flight from
	// an old start. No cross-object check-then-put is used for the cursor.
	return s.commit(ctx, state, etag)
}

func (state *WorkerMatrixState) backfillAnchor(key string) bool {
	for _, room := range state.Rooms {
		for _, gap := range room.Backfill {
			if gap.blocksDispatch() && gap.Before == key {
				return true
			}
		}
	}
	return false
}

// Retire is called by the Controller only after authoritative execution is
// terminal. A failed index cleanup cannot undo a persisted result/receipt.
func (s *WorkerMatrixStore) Retire(ctx context.Context, name string, start WorkerStart, eventKey string) error {
	state, etag, err := s.Load(ctx, name)
	if err != nil {
		return err
	}
	if state.ActiveStart != start {
		return ErrWorkerStateConflict
	}
	input, inputETag, err := s.InputSnapshot(ctx, name, eventKey)
	if err != nil {
		return err
	}
	pending, err := input.NeedsPending()
	if err != nil {
		return err
	}
	if pending {
		return ErrWorkerStateConflict
	}
	if slices.Contains(state.Pending, eventKey) {
		if state.backfillAnchor(eventKey) {
			return ErrWorkerStateConflict // Keep the queue insertion anchor until covered.
		}
		state.Pending = slices.DeleteFunc(state.Pending, func(key string) bool { return key == eventKey })
		state.GroupControls = slices.DeleteFunc(state.GroupControls, func(key string) bool { return key == eventKey })
		if _, _, err := s.commit(ctx, state, etag); err != nil {
			return err
		}
	}
	return s.reclaimMatrixPayload(ctx, eventKey, input, inputETag)
}
