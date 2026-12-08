package service

import (
	"context"
	"fmt"
	"slices"
	"time"
)

const (
	workerMatrixBackfillLimit   = 50
	workerMatrixBackfillTimeout = 2 * time.Minute
)

// Backfill retains a limited timeline's hole until pagination reaches its old
// coverage anchor. Missing end may be a visibility boundary, not that anchor.
// Both page order and pagination ownership come from the shared snapshot.
func (s *WorkerMatrixStore) Backfill(ctx context.Context, name string, start WorkerStart, expected string, page WorkerMatrixBackfill) (*WorkerMatrixState, string, error) {
	state, etag, err := s.Load(ctx, name)
	if err != nil {
		return nil, "", err
	}
	if expected == "" || etag != expected || state.ActiveStart != start {
		return nil, "", ErrWorkerStateConflict
	}
	room := state.Rooms[page.RoomID]
	gap, exists := room.Backfill[page.GapID]
	if !exists || !slices.Contains(room.Gaps, page.GapID) || page.FromToken == "" || page.FromToken != gap.FromToken {
		return nil, "", ErrWorkerStateConflict
	}
	if !gap.blocksDispatch() {
		return state, etag, nil // Duplicate notification for the same closed pagination token.
	}
	for _, input := range page.Inputs {
		if input.RoomID != page.RoomID {
			return nil, "", fmt.Errorf("%w: backfill page room changed", ErrWorkerStateInvalid)
		}
	}
	scanned := len(page.Inputs) // Compatible with old Harnesses that sent only classified rows.
	if page.Scanned != nil {
		scanned = *page.Scanned
		if scanned < len(page.Inputs) {
			return nil, "", fmt.Errorf("%w: raw page count is smaller than the accepted input count", ErrWorkerStateInvalid)
		}
	}
	deadline, deadlineErr := time.Parse(time.RFC3339Nano, gap.Deadline)
	now := time.Now()
	expired := deadlineErr == nil && !now.Before(deadline)
	if page.Degraded != "" && (page.Degraded != "timeout" || scanned != 0 || len(page.Inputs) != 0 ||
		page.NextToken != "" || (deadlineErr == nil && !expired)) {
		return nil, "", fmt.Errorf("%w: invalid backfill timeout report", ErrWorkerStateInvalid)
	}
	if expired || page.Degraded == "timeout" || scanned > workerMatrixBackfillLimit-gap.Scanned {
		// An older adapter may still fetch a larger page. Do not ingest beyond
		// the limit or move past inputs we did not retain.
		if expired || page.Degraded == "timeout" {
			gap.Degraded = "timeout"
		} else {
			gap.Degraded = "budget"
		}
		room.Backfill[page.GapID] = gap
		state.Rooms[page.RoomID] = room
		return s.commit(ctx, state, etag)
	}
	if gap.Deadline == "" {
		gap.Deadline = now.UTC().Add(workerMatrixBackfillTimeout).Format(time.RFC3339Nano)
	}
	gap.Scanned += scanned
	if page.NextToken != "" && (page.NextToken == page.FromToken || page.NextToken == page.GapID) {
		return nil, "", fmt.Errorf("%w: pagination did not advance", ErrWorkerStateInvalid)
	}
	before := len(state.Pending)
	if gap.Before != "" {
		before = slices.Index(state.Pending, gap.Before)
		if before < 0 {
			return nil, "", fmt.Errorf("%w: missing gap ordering anchor requires verification", ErrWorkerStateConflict)
		}
	}
	inputs := slices.Clone(page.Inputs)
	reached := false
	for i, input := range inputs {
		if gap.Until != "" && input.EventID == gap.Until {
			inputs, reached = inputs[:i+1], true
			break // Older history is already covered; never enqueue it again.
		}
	}
	slices.Reverse(inputs)
	keys, err := s.persistInputs(ctx, name, state, inputs)
	if err != nil {
		return nil, "", err
	}
	insert := []string{}
	var through string
	for i, key := range keys {
		input := inputs[i]
		group := input.Intent == "control" && input.Input.Type == GroupControlEvent
		if !group {
			through = input.EventID
		}
		if key != "" && key != WorkerMatrixEventKey(page.RoomID, gap.Until) && !slices.Contains(state.Pending, key) && !slices.Contains(insert, key) {
			if input.needsControlRecovery() {
				state.GroupControls = append(state.GroupControls, key)
			}
			insert = append(insert, key)
		}
	}
	state.Pending = slices.Insert(state.Pending, before, insert...)
	if through != "" && gap.Before == "" && room.Gaps[len(room.Gaps)-1] == page.GapID && room.Through == gap.Until {
		room.Through = through
	}
	if len(insert) > 0 {
		// Consecutive filtered windows can share a right-hand anchor.
		// Older pages belong before this page, whichever gap is filled first.
		for _, id := range room.Gaps[:slices.Index(room.Gaps, page.GapID)] {
			if older, ok := room.Backfill[id]; ok && older.blocksDispatch() && older.Before == gap.Before {
				older.Before = insert[0]
				room.Backfill[id] = older
			}
		}
		gap.Before = insert[0]
	}
	if reached || (gap.Until == "" && page.NextToken == "") {
		room.Gaps = slices.DeleteFunc(room.Gaps, func(id string) bool { return id == page.GapID })
		delete(room.Backfill, page.GapID)
	} else {
		if page.NextToken != "" {
			gap.FromToken, gap.Boundary = page.NextToken, false
			if gap.Scanned >= workerMatrixBackfillLimit {
				gap.Degraded = "budget"
			}
		} else {
			gap.Boundary = true // Retained for verification/permission repair.
			gap.Degraded = "boundary"
		}
		room.Backfill[page.GapID] = gap
	}
	state.Rooms[page.RoomID] = room
	return s.commit(ctx, state, etag)
}
