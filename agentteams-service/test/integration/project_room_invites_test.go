//go:build integration

package integration

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func TestProjectRoomInviteTargetsOnlyActiveDirectHumans(t *testing.T) {
	ctx := context.Background()
	s, _ := newTaskStore(t)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	suffix := task.NewID()

	projPrimary := task.NewID()
	projTeamOnly := task.NewID()
	projNonPrimary := task.NewID()
	projTaskRoom := task.NewID()
	projInvalidated := task.NewID()
	allProjects := []string{projPrimary, projTeamOnly, projNonPrimary, projTaskRoom, projInvalidated}

	ownerUID := task.NewID()
	ownerUsername := "owner-" + suffix
	adminUID := task.NewID()
	adminUsername := "admin-" + suffix
	reviewerUID := task.NewID()
	contributorUID := task.NewID()
	readerUID := task.NewID()
	deletedUID := task.NewID()
	inactiveUID := task.NewID()
	noMatrixUID := task.NewID()
	nonPrimaryUID := task.NewID()
	taskRoomUID := task.NewID()
	invalidatedUID := task.NewID()
	workerRef := "worker-" + suffix
	allHumans := []string{
		ownerUID, adminUID, reviewerUID, contributorUID, readerUID,
		deletedUID, inactiveUID, noMatrixUID, nonPrimaryUID, taskRoomUID, invalidatedUID,
	}

	roomPrimary := "!invite-primary-" + suffix + ":mtx"
	roomTeamOnly := "!invite-team-" + suffix + ":mtx"
	roomNonPrimary := "!invite-nonprimary-" + suffix + ":mtx"
	roomTask := "!invite-task-" + suffix + ":mtx"
	roomInvalidated := "!invite-invalidated-" + suffix + ":mtx"
	allRooms := []string{roomPrimary, roomTeamOnly, roomNonPrimary, roomTask, roomInvalidated}

	ownerMatrix := "@owner-" + suffix + ":mtx"
	adminMatrix := "@admin-" + suffix + ":mtx"
	reviewerMatrix := "@reviewer-" + suffix + ":mtx"
	contributorMatrix := "@contributor-" + suffix + ":mtx"
	readerMatrix := "@reader-" + suffix + ":mtx"

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		for _, uid := range allHumans {
			_, _ = s.Res.ExecContext(cleanupCtx, "DELETE FROM human_deletions WHERE human_uid = ?", uid)
			_, _ = s.Res.ExecContext(cleanupCtx, "DELETE FROM humans WHERE human_uid = ?", uid)
		}
		for _, room := range allRooms {
			_, _ = s.Res.ExecContext(cleanupCtx, "DELETE FROM project_rooms WHERE room_id = ?", room)
		}
		for _, project := range allProjects {
			_, _ = s.DB.ExecContext(cleanupCtx, "DELETE FROM project_members WHERE project_uid = ?", project)
			_, _ = s.DB.ExecContext(cleanupCtx, "DELETE FROM project_teams WHERE project_uid = ?", project)
		}
	})

	insertHuman := func(uid, username, phase, matrixUserID string) {
		t.Helper()
		doc := fmt.Sprintf(`{"metadata":{"name":%q},"spec":{"displayName":%q},"status":{"phase":%q,"matrixUserID":%q}}`,
			username, username, phase, matrixUserID)
		if _, err := s.Res.ExecContext(ctx,
			"INSERT INTO humans (human_uid, username, human_json, updated_at) VALUES (?, ?, ?, ?)",
			uid, username, doc, now); err != nil {
			t.Fatalf("insert human %s: %v", uid, err)
		}
	}
	insertMember := func(projectUID, principalUID, role string) {
		t.Helper()
		if _, err := s.DB.ExecContext(ctx,
			"INSERT INTO project_members (project_uid, principal_uid, role, version, created_at, updated_at) VALUES (?, ?, ?, 1, ?, ?)",
			projectUID, principalUID, role, now, now); err != nil {
			t.Fatalf("insert member %s/%s: %v", projectUID, principalUID, err)
		}
	}
	insertRoom := func(roomID, projectUID, role string, primary bool, invalidatedAt any) {
		t.Helper()
		if _, err := s.Res.ExecContext(ctx,
			"INSERT INTO project_rooms (room_id, project_uid, role, is_primary, created_at, invalidated_at) VALUES (?, ?, ?, ?, ?, ?)",
			roomID, projectUID, role, primary, now, invalidatedAt); err != nil {
			t.Fatalf("insert room %s: %v", roomID, err)
		}
	}

	insertHuman(ownerUID, ownerUsername, "Active", ownerMatrix)
	insertHuman(adminUID, adminUsername, "Active", adminMatrix)
	insertHuman(reviewerUID, "reviewer-"+suffix, "Active", reviewerMatrix)
	insertHuman(contributorUID, "contributor-"+suffix, "Active", contributorMatrix)
	insertHuman(readerUID, "reader-"+suffix, "Active", readerMatrix)
	insertHuman(deletedUID, "deleted-"+suffix, "Active", "@deleted-"+suffix+":mtx")
	insertHuman(inactiveUID, "inactive-"+suffix, "Pending", "@inactive-"+suffix+":mtx")
	insertHuman(noMatrixUID, "nomatrix-"+suffix, "Active", "")
	insertHuman(nonPrimaryUID, "nonprimary-"+suffix, "Active", "@nonprimary-"+suffix+":mtx")
	insertHuman(taskRoomUID, "taskroom-"+suffix, "Active", "@taskroom-"+suffix+":mtx")
	insertHuman(invalidatedUID, "invalidated-"+suffix, "Active", "@invalidated-"+suffix+":mtx")
	if _, err := s.Res.ExecContext(ctx,
		"INSERT INTO human_deletions (human_uid, deleted_at, reason) VALUES (?, ?, 'test')",
		deletedUID, now); err != nil {
		t.Fatalf("tombstone human: %v", err)
	}

	insertRoom(roomPrimary, projPrimary, "project", true, nil)
	insertRoom(roomTeamOnly, projTeamOnly, "project", true, nil)
	insertRoom(roomNonPrimary, projNonPrimary, "project", false, nil)
	insertRoom(roomTask, projTaskRoom, "task", true, nil)
	insertRoom(roomInvalidated, projInvalidated, "project", true, now)

	insertMember(projPrimary, ownerUID, "owner")
	insertMember(projPrimary, ownerUsername, "owner")
	insertMember(projPrimary, adminUsername, "admin")
	insertMember(projPrimary, reviewerUID, "reviewer")
	insertMember(projPrimary, contributorUID, "contributor")
	insertMember(projPrimary, readerUID, "reader")
	insertMember(projPrimary, workerRef, "contributor")
	insertMember(projPrimary, deletedUID, "reader")
	insertMember(projPrimary, inactiveUID, "reader")
	insertMember(projPrimary, noMatrixUID, "reader")
	insertMember(projNonPrimary, nonPrimaryUID, "admin")
	insertMember(projTaskRoom, taskRoomUID, "admin")
	insertMember(projInvalidated, invalidatedUID, "admin")
	if _, err := s.DB.ExecContext(ctx,
		"INSERT INTO project_teams (project_uid, team_uid, workspace_scope, access_mode, version, created_at, updated_at) VALUES (?, ?, ?, 'rw', 1, ?, ?)",
		projTeamOnly, task.NewID(), "workstreams/"+suffix+"/", now, now); err != nil {
		t.Fatalf("insert team grant: %v", err)
	}

	invites, err := s.ListProjectRoomInvites(ctx)
	if err != nil {
		t.Fatalf("list project room invites: %v", err)
	}
	want := []string{adminMatrix, contributorMatrix, ownerMatrix, readerMatrix, reviewerMatrix}
	sort.Strings(want)
	if len(invites) != len(want) {
		t.Fatalf("invites = %+v, want %d direct-human invites for %s", invites, len(want), roomPrimary)
	}
	for i, invite := range invites {
		if invite.RoomID != roomPrimary || invite.MatrixUserID != want[i] {
			t.Fatalf("invite[%d] = %+v, want room %s matrix %s", i, invite, roomPrimary, want[i])
		}
	}
}
