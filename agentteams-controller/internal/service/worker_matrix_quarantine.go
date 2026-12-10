package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// WorkerMatrixQuarantine retains proof that a permanently unsupported live
// event was deliberately not admitted. It never includes the event payload.
type WorkerMatrixQuarantine struct {
	RoomID  string `json:"room_id"`
	EventID string `json:"event_id"`
	Reason  string `json:"reason"`
	Digest  string `json:"digest"`
}

type workerMatrixQuarantineMarker struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
	MemberPrefix  string `json:"member_prefix"`
	WorkerMatrixQuarantine
}

const workerMatrixQuarantineKind = "WorkerMatrixIntakeQuarantine"

func validMatrixQuarantineIdentity(value, prefix string) bool {
	return len(value) > 1 && len(value) <= 512 && strings.HasPrefix(value, prefix) &&
		strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

func (q WorkerMatrixQuarantine) valid() bool {
	decoded, err := hex.DecodeString(q.Digest)
	return validMatrixQuarantineIdentity(q.RoomID, "!") && validMatrixQuarantineIdentity(q.EventID, "$") &&
		(q.Reason == "unsupported_encrypted_event" || q.Reason == "malformed_message") &&
		err == nil && len(decoded) == sha256.Size && strings.ToLower(q.Digest) == q.Digest
}

func decodeMatrixQuarantine(data []byte, prefix, key string) (*workerMatrixQuarantineMarker, error) {
	var marker workerMatrixQuarantineMarker
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&marker); err != nil || !json.Valid(data) || marker.Kind != workerMatrixQuarantineKind || marker.SchemaVersion != 1 || marker.MemberPrefix != prefix ||
		!marker.WorkerMatrixQuarantine.valid() || WorkerMatrixEventKey(marker.RoomID, marker.EventID) != key {
		return nil, fmt.Errorf("%w: unsupported or foreign Matrix quarantine marker", ErrWorkerStateInvalid)
	}
	return &marker, nil
}

func validateMatrixQuarantine(inputs []WorkerMatrixInput, quarantine []WorkerMatrixQuarantine) error {
	if len(quarantine) == 0 {
		return nil
	}
	keys := make(map[string]bool, len(inputs)+len(quarantine))
	for _, input := range inputs {
		keys[WorkerMatrixEventKey(input.RoomID, input.EventID)] = true
	}
	for _, q := range quarantine {
		if !q.valid() {
			return fmt.Errorf("%w: valid Matrix quarantine identity, reason and digest required", ErrWorkerStateInvalid)
		}
		key := WorkerMatrixEventKey(q.RoomID, q.EventID)
		if keys[key] {
			return fmt.Errorf("%w: an intake event may appear only once in quarantine and not in accepted input", ErrWorkerStateInvalid)
		}
		keys[key] = true
	}
	return nil
}

func (s *WorkerMatrixStore) persistMatrixQuarantine(ctx context.Context, name string, rows []WorkerMatrixQuarantine) error {
	prefix, err := workerMatrixPrefix(name)
	if err != nil {
		return err
	}
	for _, row := range rows {
		key := WorkerMatrixEventKey(row.RoomID, row.EventID)
		// The disposition is diagnostic. It must not prevent a later capable
		// decoder from admitting the actual event into its normal slot.
		path := prefix + "/runtime/matrix/intake-quarantine/" + key + ".json"
		marker := workerMatrixQuarantineMarker{SchemaVersion: 1, Kind: workerMatrixQuarantineKind, MemberPrefix: prefix, WorkerMatrixQuarantine: row}
		data, err := json.Marshal(marker)
		if err != nil {
			return err
		}
		if err := s.Storage.PutObjectIfAbsent(ctx, path, data); err != nil && !errors.Is(err, oss.ErrPreconditionFailed) {
			return err
		}
		stored, err := s.Storage.GetObject(ctx, path)
		if err != nil {
			return fmt.Errorf("Matrix quarantine persistence could not be verified: %w", errors.Join(err, oss.ErrStorageUnavailable))
		}
		if _, err := decodeMatrixQuarantine(stored, prefix, key); err != nil {
			return err
		}
		// Preserve the first diagnostic observation, even if another raw view
		// reports a different supported reason. Neither observation admits work.
	}
	return nil
}
