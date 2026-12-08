package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// WorkerMatrixGroupRun persists the authority advertised for a group turn.
// Its lifetime is independent of the process polling that turn's Matrix room.
type WorkerMatrixGroupRun struct {
	RoomID      string      `json:"room_id"`
	Controllers []string    `json:"controllers"`
	Owner       WorkerStart `json:"owner"`
	Ended       bool        `json:"ended"`
}

func groupRunKey(name, run string) (string, error) {
	prefix, err := workerMatrixPrefix(name)
	if err != nil {
		return "", err
	}
	if _, err := hex.DecodeString(run); (len(run) != 32 || err != nil) &&
		(!strings.HasPrefix(run, "$") || len(run) > 512 || strings.ContainsAny(run, "\r\n \t")) {
		return "", ErrWorkerStateInvalid
	}
	return prefix + "/runtime/matrix/group-runs/" + workerMatrixIdentity(run) + ".json", nil
}

func (s *WorkerMatrixStore) GroupRun(ctx context.Context, name, run string) (WorkerMatrixGroupRun, string, error) {
	var record WorkerMatrixGroupRun
	key, err := groupRunKey(name, run)
	if err != nil {
		return record, "", err
	}
	data, err := s.Storage.GetObject(ctx, key)
	if err != nil {
		return record, "", err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, "", err
	}
	return record, workerMatrixETag(data), nil
}

func (s *WorkerMatrixStore) SaveGroupRun(ctx context.Context, name, run string, record WorkerMatrixGroupRun, ending bool) (WorkerMatrixGroupRun, error) {
	key, err := groupRunKey(name, run)
	if err != nil {
		return record, err
	}
	saved, etag, err := s.GroupRun(ctx, name, run)
	if err == nil {
		if saved.Owner != record.Owner || (!ending && (saved.Ended || saved.RoomID != record.RoomID || !slices.Equal(saved.Controllers, record.Controllers))) {
			return saved, ErrWorkerStateConflict
		}
		if !ending || saved.Ended {
			return saved, nil
		}
		saved.Ended = true
	} else if ending || !errors.Is(err, os.ErrNotExist) {
		return saved, err
	} else {
		saved = record
	}
	strict, ok := s.Storage.(interface {
		PutObjectIfNoneMatchStrict(context.Context, string, []byte) error
		PutObjectIfMatchStrict(context.Context, string, []byte, string) error
	})
	if !ok {
		return saved, errors.New("conditional group run storage unavailable")
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return saved, err
	}
	if ending {
		err = strict.PutObjectIfMatchStrict(ctx, key, data, etag)
	} else {
		err = strict.PutObjectIfNoneMatchStrict(ctx, key, data)
	}
	if errors.Is(err, oss.ErrPreconditionFailed) {
		err = ErrWorkerStateConflict
	}
	return saved, err
}
