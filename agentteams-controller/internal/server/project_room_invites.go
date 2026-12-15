package server

// Project room invite sync: the missing link between a project's data ACL
// and Matrix room membership. Every cycle the leader replica reads the
// service's direct-human invitation targets for active primary project
// rooms and asks the Matrix client to invite each human. It is one-way and
// idempotent: the Matrix client treats an already-joined or already-invited
// user as success, and a failed invitation is retried on the next cycle.
// Revocation and team-derived invitations are intentionally out of scope.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
)

const projectRoomInvitesPath = "/internal/v1/projects/room-invites"

const projectRoomInvitesBodyLimit = 4 << 20

// ProjectRoomInviteSyncer periodically invites direct human project ACL
// members to the project's active primary Matrix room.
type ProjectRoomInviteSyncer struct {
	Matrix   matrix.Client
	BaseURL  string
	Token    string
	Interval time.Duration
	HTTP     *http.Client
	Now      func() time.Time
}

// NewProjectRoomInviteSyncer builds the sync runnable with the controller's
// existing Matrix client and service endpoint/token pair.
func NewProjectRoomInviteSyncer(matrixClient matrix.Client, baseURL, token string) *ProjectRoomInviteSyncer {
	return &ProjectRoomInviteSyncer{
		Matrix:   matrixClient,
		BaseURL:  baseURL,
		Token:    token,
		Interval: 30 * time.Second,
		HTTP:     &http.Client{Timeout: 10 * time.Second},
		Now:      time.Now,
	}
}

// NeedLeaderElection makes only the leader replica run the sync. Invites are
// idempotent, but duplicate polling and Matrix traffic are unnecessary.
func (s *ProjectRoomInviteSyncer) NeedLeaderElection() bool { return true }

// Start implements manager.Runnable and stops when ctx is cancelled.
func (s *ProjectRoomInviteSyncer) Start(ctx context.Context) error {
	if s.Matrix == nil || strings.TrimSpace(s.BaseURL) == "" || strings.TrimSpace(s.Token) == "" {
		return nil
	}
	interval := s.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	logger := log.FromContext(ctx).WithName("project-room-invites")
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := s.SyncOnce(ctx); err != nil && ctx.Err() == nil {
			logger.Error(err, "project room invite sync failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

type projectRoomInviteTarget struct {
	RoomID       string `json:"room_id"`
	MatrixUserID string `json:"matrix_user_id"`
}

type projectRoomInviteTargets struct {
	Invites []projectRoomInviteTarget `json:"invites"`
}

// SyncOnce fetches one invitation target batch and invites each human to its
// room. A service request/decode failure is returned for retry; individual
// Matrix failures are logged and retried on the next cycle.
func (s *ProjectRoomInviteSyncer) SyncOnce(ctx context.Context) error {
	if s.Matrix == nil || strings.TrimSpace(s.BaseURL) == "" || strings.TrimSpace(s.Token) == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		trimTrailingSlash(s.BaseURL)+projectRoomInvitesPath, nil)
	if err != nil {
		return fmt.Errorf("build project room invite request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set(internalTimestampHeader, s.now().UTC().Format(time.RFC3339))
	req.Header.Set(internalRequestIDHeader, newPushID())

	resp, err := s.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("get project room invite targets: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("project room invite targets rejected: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, projectRoomInvitesBodyLimit))
	if err != nil {
		return fmt.Errorf("read project room invite targets: %w", err)
	}
	var targets projectRoomInviteTargets
	if err := json.Unmarshal(body, &targets); err != nil {
		return fmt.Errorf("decode project room invite targets: %w", err)
	}

	seen := make(map[string]bool, len(targets.Invites))
	logger := log.FromContext(ctx).WithName("project-room-invites")
	for _, target := range targets.Invites {
		roomID := strings.TrimSpace(target.RoomID)
		matrixUserID := strings.TrimSpace(target.MatrixUserID)
		if roomID == "" || matrixUserID == "" {
			continue
		}
		key := roomID + "\x00" + matrixUserID
		if seen[key] {
			continue
		}
		seen[key] = true
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.Matrix.InviteToRoom(ctx, roomID, matrixUserID); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			logger.Error(err, "project room invite failed", "room_id", roomID, "matrix_user_id", matrixUserID)
		}
	}
	return nil
}

func (s *ProjectRoomInviteSyncer) httpClient() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (s *ProjectRoomInviteSyncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
