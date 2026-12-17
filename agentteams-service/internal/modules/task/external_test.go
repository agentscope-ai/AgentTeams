package task

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestExternalTaskActionMatrix(t *testing.T) {
	allowed := []Action{ActionStart, ActionSubmit, ActionBlock}
	denied := []Action{ActionPrepare, ActionAssign, ActionAccept, ActionReject, ActionCancel, ActionComplete, ActionRestore, ActionReopen}
	for _, a := range allowed {
		if !externalTaskActionAllowed(a) {
			t.Errorf("external worker should be allowed %s", a)
		}
	}
	for _, a := range denied {
		if externalTaskActionAllowed(a) {
			t.Errorf("external worker must be denied %s", a)
		}
	}
}

func TestExternalCanExecuteTask(t *testing.T) {
	ext := Actor{Type: "external", ID: "assistant"}
	assigned := &Task{AssigneeID: "assistant"}
	assignedMatrix := &Task{AssigneeID: "@assistant:test"}
	assignedOther := &Task{AssigneeID: "worker-1"}
	created := &Task{CreatorType: "external", CreatorID: "assistant"}
	createdOther := &Task{CreatorType: "external", CreatorID: "other"}
	if !externalCanExecuteTask(assigned, ext) {
		t.Fatal("assigned name must match")
	}
	if !externalCanExecuteTask(assignedMatrix, ext) {
		t.Fatal("assigned Matrix id must match")
	}
	if externalCanExecuteTask(assignedOther, ext) {
		t.Fatal("another assignee's task must be denied")
	}
	if !externalCanExecuteTask(created, ext) {
		t.Fatal("creator-owned unassigned task must match")
	}
	if externalCanExecuteTask(createdOther, ext) {
		t.Fatal("another creator's task must be denied")
	}
	if !externalCanExecuteTask(assignedOther, Actor{Type: "worker", ID: "worker-1"}) {
		t.Fatal("non-external execution behavior must be unchanged")
	}
}

func TestTaskRelatedToLeaderAssignedMain(t *testing.T) {
	main := &Task{AssigneeID: "@deepworker:matrix-local.agentteams.io:20080", AssigneeType: "worker"}
	if !taskRelatedToActor(main, "leader", "deepworker") {
		t.Fatal("leader must be related to a task assigned to its worker identity")
	}
	if taskRelatedToActor(main, "leader", "other-worker") {
		t.Fatal("another leader must not be related")
	}
}

func TestTaskAssignedByLeaderRelation(t *testing.T) {
	assigned := &Task{
		AssigneeType: "external", AssigneeID: "assistant",
		MetadataJSON: []byte(`{"task_notifications":{"assigned":{"actor_role":"team-leader","actor_name":"deepworker"}}}`),
	}
	if !taskAssignedByLeader(assigned, "deepworker") {
		t.Fatal("assigning leader must be recognised")
	}
	if !taskAssignedByLeader(assigned, "@deepworker:matrix-local.agentteams.io:20080") {
		t.Fatal("Matrix user id must match the bare leader name")
	}
	if taskAssignedByLeader(assigned, "other-leader") {
		t.Fatal("another leader must not match")
	}
	if !taskRelatedToActor(assigned, "leader", "deepworker") {
		t.Fatal("assigning leader must be related to the execution task")
	}
	if taskRelatedToActor(assigned, "leader", "other-leader") {
		t.Fatal("unrelated leader must not be related")
	}
	if taskRelatedToActor(&Task{}, "leader", "deepworker") {
		t.Fatal("task without an assignment intent must not relate")
	}
}

func TestExternalAssigneeAcceptanceRules(t *testing.T) {
	task := &Task{
		AssigneeType: "external", AssigneeID: "assistant",
		CreatorType: "human", CreatorID: "alice",
	}
	owner := Actor{Type: "human", ID: "alice"}
	otherHuman := Actor{Type: "human", ID: "bob"}
	leader := Actor{Type: "leader", ID: "lead-a"}
	otherLeader := Actor{Type: "leader", ID: "lead-b"}
	self := Actor{Type: "human", ID: "assistant"}
	if err := externalAssigneeAcceptance(task, ActionAccept, owner); err != nil {
		t.Fatalf("owner acceptance denied: %v", err)
	}
	if err := externalAssigneeAcceptance(task, ActionReject, owner); err != nil {
		t.Fatalf("owner rejection denied: %v", err)
	}
	for _, action := range []Action{ActionAccept, ActionReject, ActionComplete} {
		if err := externalAssigneeAcceptance(task, action, otherHuman); !errors.Is(err, ErrForbidden) {
			t.Fatalf("other human %s err = %v, want forbidden", action, err)
		}
		if err := externalAssigneeAcceptance(task, action, self); !errors.Is(err, ErrForbidden) {
			t.Fatalf("self %s err = %v, want forbidden", action, err)
		}
	}
	// Owner task represented via on_behalf_of assignee alias: still no self-approval.
	onBehalfSelf := Actor{Type: "human", ID: "alice", OnBehalfOfID: "assistant"}
	if err := externalAssigneeAcceptance(task, ActionAccept, onBehalfSelf); !errors.Is(err, ErrForbidden) {
		t.Fatalf("on_behalf_of assignee self approval err = %v, want forbidden", err)
	}
	// Execution actions are not acceptance decisions: the assignee must be
	// able to start, submit and block its own external task.
	for _, action := range []Action{ActionStart, ActionSubmit, ActionBlock} {
		if err := externalAssigneeAcceptance(task, action, Actor{Type: "external", ID: "assistant"}); err != nil {
			t.Fatalf("assignee %s denied: %v", action, err)
		}
	}

	// Team task created by a Leader: only that Leader accepts.
	leaderCreated := &Task{AssigneeType: "external", AssigneeID: "assistant", CreatorType: "leader", CreatorID: "lead-a"}
	if err := externalAssigneeAcceptance(leaderCreated, ActionAccept, leader); err != nil {
		t.Fatalf("leader acceptance denied: %v", err)
	}
	if err := externalAssigneeAcceptance(leaderCreated, ActionAccept, otherLeader); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other leader acceptance err = %v, want forbidden", err)
	}
	if err := externalAssigneeAcceptance(leaderCreated, ActionAccept, owner); !errors.Is(err, ErrForbidden) {
		t.Fatalf("owner must not accept a leader-assigned team task: %v", err)
	}

	// Controller plan dispatch carries the assigning Leader in metadata.
	planned := &Task{
		AssigneeType: "external", AssigneeID: "assistant",
		CreatorType: "system", CreatorID: "controller-task-state",
		MetadataJSON: []byte(`{"task_notifications":{"assigned":{"actor_role":"team-leader","actor_name":"lead-a"}}}`),
	}
	if err := externalAssigneeAcceptance(planned, ActionAccept, leader); err != nil {
		t.Fatalf("assigning leader acceptance denied: %v", err)
	}
	if err := externalAssigneeAcceptance(planned, ActionAccept, otherLeader); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other leader on planned task err = %v, want forbidden", err)
	}
	if err := externalAssigneeAcceptance(planned, ActionAccept, owner); !errors.Is(err, ErrForbidden) {
		t.Fatalf("owner on leader-planned task err = %v, want forbidden", err)
	}

	// L1 owner tasks are materialized with a human-attested system actor.
	l1Task := &Task{AssigneeType: "external", AssigneeID: "assistant", CreatorType: "system", CreatorID: "root"}
	l1Owner := Actor{Type: "system", ID: "root", Human: true}
	if err := externalAssigneeAcceptance(l1Task, ActionAccept, l1Owner); err != nil {
		t.Fatalf("L1 human owner acceptance denied: %v", err)
	}
	if err := externalAssigneeAcceptance(l1Task, ActionAccept, Actor{Type: "system", ID: "controller"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-human system acceptance err = %v, want forbidden", err)
	}

	// Non-external tasks keep the pre-existing behavior.
	workerTask := &Task{AssigneeID: "w1", CreatorType: "system", CreatorID: "controller"}
	if err := externalAssigneeAcceptance(workerTask, ActionAccept, otherHuman); err != nil {
		t.Fatalf("non-external task changed behavior: %v", err)
	}
}

func TestExternalStatusLane(t *testing.T) {
	if !externalStatusLane(StateAssigned, StateInProgress) || !externalStatusLane(StateInProgress, StateSubmitted) {
		t.Fatal("worker execution lanes must be allowed")
	}
	for _, to := range []State{StateCompleted, StateCancelled, StateRevision, StateBlocked} {
		if externalStatusLane(StateInProgress, to) || externalStatusLane(StateSubmitted, to) {
			t.Fatalf("external worker must not transition to %s via meta commit", to)
		}
	}
}

func TestExternalWorkerApprovalSurfacesDeniedAtHandler(t *testing.T) {
	h := &Handler{}
	external := map[string]string{"X-Atf-Actor-Type": "external", "X-Atf-Actor": "assistant"}
	cases := []struct {
		name string
		path string
		call func(http.ResponseWriter, *http.Request)
	}{
		{"reassign", "/internal/v1/tasks/t1/reassign", h.reassign},
		{"reopen", "/internal/v1/tasks/t1/reopen", h.reopenTask},
		{"restore checkpoint", "/internal/v1/tasks/t1/checkpoints/cp-1:restore", h.restoreTaskCheckpoint},
		{"review", "/internal/v1/tasks/t1/reviews", h.reviewTask},
		{"request restore approval", "/internal/v1/tasks/t1/approvals", h.requestRestore},
		{"unblock", "/internal/v1/tasks/t1/unblock", h.unblock},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, nil)
			for k, v := range external {
				req.Header.Set(k, v)
			}
			req.SetPathValue("id", "t1")
			req.SetPathValue("cid", "cp-1:restore")
			rec := httptest.NewRecorder()
			tc.call(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s status = %d body=%s, want 403", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestExternalWorkerProgressRequiresOwnTask(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := metaStore(t, db)
	progressSelect := regexp.QuoteMeta("SELECT status, project_uid, COALESCE(assignee_id,''), COALESCE(creator_type,''), COALESCE(creator_id,'') FROM tasks WHERE id = ? FOR UPDATE")
	// Foreign task: hidden as forbidden before any event write.
	mock.ExpectBegin()
	mock.ExpectQuery(progressSelect).WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"status", "project_uid", "assignee_id", "creator_type", "creator_id"}).
			AddRow("in_progress", "proj-1", "someone-else", "system", "controller"))
	mock.ExpectRollback()
	if _, err := s.AppendProgress(context.Background(), "task-1", ProgressInput{Status: "working"}, Actor{Type: "external", ID: "assistant"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("foreign progress err = %v, want forbidden", err)
	}
	// Own task: the progress event is recorded.
	mock.ExpectBegin()
	mock.ExpectQuery(progressSelect).WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"status", "project_uid", "assignee_id", "creator_type", "creator_id"}).
			AddRow("in_progress", "proj-1", "assistant", "system", "controller"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT COALESCE(MAX(seq), 0) + 1 FROM task_events WHERE task_id = ?")).
		WithArgs("task-1").
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(1))
	mock.ExpectExec("INSERT INTO task_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO .*audit_events").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	out, err := s.AppendProgress(context.Background(), "task-1", ProgressInput{Status: "working", Notes: "half done"}, Actor{Type: "external", ID: "assistant"})
	if err != nil || out["recorded"] != true {
		t.Fatalf("own progress = %v err=%v", out, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("expectations: %v", err)
	}
}
