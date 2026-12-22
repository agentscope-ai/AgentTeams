package server

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const topicDaysEnv = "AGENTTEAMS_ASSISTANT_TOPIC_AUTO_ARCHIVE_DAYS"

var topicUserDir = regexp.MustCompile("^[0-9a-f]{32}$")
var topicFile = regexp.MustCompile("^[0-9a-f]{64}[.]json$")

// Keep topic policy independent of task state. This only changes directory
// visibility. Matrix history, membership and native sessions stay intact.
func (h *TaskRoomArchiveHandler) runTopicArchive(ctx context.Context) {
	window, err := archiveWindow(os.Getenv(topicDaysEnv))
	if err != nil {
		log.FromContext(ctx).Error(fmt.Errorf("expected 0..365 days"), "Invalid "+topicDaysEnv)
		return
	}
	if window == 0 || h.deps.OSS == nil || h.deps.MatrixClient == nil || h.deps.MatrixConfig.ServerURL == "" {
		return
	}
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			scan, cancel := context.WithTimeout(ctx, time.Hour)
			err := h.archiveIdleTopics(scan, time.Now(), window)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.FromContext(ctx).Error(err, "Assistant topic scan incomplete")
			}
			timer.Reset(24 * time.Hour)
		}
	}
}

func (h *TaskRoomArchiveHandler) archiveIdleTopics(ctx context.Context, now time.Time, window time.Duration) error {
	a := NewAssistantHandler(h.deps)
	if a.reader() == nil || window <= 0 {
		return nil
	}
	var managers v1.ManagerList
	if err := a.reader().List(ctx, &managers, client.InNamespace(h.deps.Namespace)); err != nil {
		return err
	}
	teams, err := h.teams(ctx)
	if err != nil {
		return err
	}
	belongs := func(labels map[string]string) bool {
		return h.deps.ControllerName == "" || labels[v1.LabelController] == h.deps.ControllerName
	}
	var roots []string
	for _, m := range managers.Items {
		if m.DeletionTimestamp.IsZero() && belongs(m.Labels) {
			roots = append(roots, "manager/roles/"+m.Name+"/users/")
		}
	}
	for _, t := range teams {
		if t.DeletionTimestamp.IsZero() && belongs(t.Labels) {
			roots = append(roots, "teams/"+t.Name+"/roles/leader/users/")
		}
	}
	token, err := h.adminToken(ctx)
	if err != nil || token == "" {
		return fmt.Errorf("Matrix history unavailable")
	}
	failures := 0
	for _, root := range roots {
		users, err := h.deps.OSS.ListObjects(ctx, root)
		if err != nil {
			failures++
			continue
		}
		seen := map[string]bool{}
		for _, entry := range users {
			user, _, _ := strings.Cut(entry, "/")
			if seen[user] || !topicUserDir.MatchString(user) {
				continue
			}
			seen[user] = true
			prefix := root + user + "/topics/"
			dirs, err := h.deps.OSS.ListObjects(ctx, prefix)
			if err != nil {
				failures++
				continue
			}
			for _, file := range dirs {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !topicFile.MatchString(file) {
					continue
				}
				if err := h.archiveTopicDirectory(ctx, a, token, prefix+file, now, now.Add(-window)); err != nil {
					failures++
				}
			}
		}
	}
	if failures > 0 {
		return fmt.Errorf("%d assistant directory scans incomplete", failures)
	}
	return nil
}

func (h *TaskRoomArchiveHandler) archiveTopicDirectory(ctx context.Context, a *AssistantHandler, token, key string, now, cutoff time.Time) error {
	var topics []assistantTopic
	revision, err := a.load(ctx, key, &topics)
	if err != nil {
		return err
	}
	dirty := false
	var incomplete error
	for i, t := range topics {
		if t.Deleting || t.Deleted || t.ArchivedAt != 0 || !strings.HasPrefix(t.RoomID, "!") || t.CreatedAt <= 0 || max(t.CreatedAt, t.RestoredAt) > cutoff.UnixMilli() {
			continue
		}
		idle, err := h.roomIdle(ctx, token, t.RoomID, cutoff, time.UnixMilli(t.CreatedAt).UTC().Format(time.RFC3339))
		if err != nil {
			incomplete = err
			continue
		}
		if idle {
			topics[i].ArchivedAt = now.UnixMilli()
			dirty = true
		}
	}
	if dirty {
		// A concurrent restore, rename or creation wins over this scan.
		if _, err := a.save(ctx, key, topics, revision); err != nil {
			return err
		}
	}
	return incomplete
}
