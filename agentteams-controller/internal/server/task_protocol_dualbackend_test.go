// task_protocol_dualbackend_test.go — file+r1 dual-backend parameterized
// matrix for the task/v1 protocol operation surface.
//
// The design document requires that the file backend and the (future)
// database backend pass the same test. Each matrix case below runs one
// protocol operation against both
//
//   - file-backend: fileTaskStateBackend over ossfake.Memory (current
//     production shape);
//   - r1-backend:   r1TaskStateBackend over an in-process fake taskforge
//     service (r1_fake_service_test.go) implementing the source-verified
//     R1 service semantics (typed row + metadata_json residual, version
//     CAS, 9-state machine).
//
// Cases assert HTTP status parity, response semantic parity, and final
// backend-state parity, including the bounded-retry behaviour when the CAS
// fails (conflict-reload cases). Where the two backends genuinely diverge
// today, the case pins the observed per-side behaviour (file=X / r1=Y) so
// the divergence stays visible while the suite stays green; every such
// divergence is logged in e4-dualbackend-report.md with its root cause.
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"

	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Keys shared by the dual-backend matrix.
const (
	dualBeginKey       = "teams/alpha-team/shared/tasks/t1/meta.json"
	dualBeginSpecKey   = "teams/alpha-team/shared/tasks/t1/spec.md"
	dualCompleteKey    = "teams/alpha/shared/tasks/main/meta.json"
	dualCompleteChild  = "teams/alpha/shared/tasks/t1/meta.json"
	dualCancelMainKey  = "teams/alpha-team/shared/tasks/main/meta.json"
	dualCancelChildKey = "teams/alpha-team/shared/tasks/t1/meta.json"
	dualCreateKey      = "teams/alpha-team/shared/tasks/main2/meta.json"
)

// ---------------------------------------------------------------------------
// Storage / backend wiring
// ---------------------------------------------------------------------------

// conflictInjectorOSS models a concurrent writer landing between the
// controller read and the CAS: for at most one armed key it fires — an
// unconditional PutObject of mutate(current) followed by a failed strict
// CAS — which is exactly the interleaving PutObjectIfMatchStrict models on
// real storage.
type conflictInjectorOSS struct {
	*mcLikeOSS
	mu       sync.Mutex
	armed    map[string]func([]byte) []byte
	injected int
}

func newConflictInjectorOSS(t *testing.T, store *ossfake.Memory) *conflictInjectorOSS {
	t.Helper()
	return &conflictInjectorOSS{
		mcLikeOSS: &mcLikeOSS{Memory: store},
		armed:     map[string]func([]byte) []byte{},
	}
}

func (c *conflictInjectorOSS) arm(key string, mutate func([]byte) []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed[key] = mutate
}

func (c *conflictInjectorOSS) PutObjectIfMatchStrict(ctx context.Context, key string, data []byte, matchETag string) error {
	c.mu.Lock()
	mutate, ok := c.armed[key]
	if ok {
		delete(c.armed, key)
		c.injected++
	}
	c.mu.Unlock()
	if !ok {
		return c.Memory.PutObjectIfMatchStrict(ctx, key, data, matchETag)
	}
	current, err := c.Memory.GetObject(ctx, key)
	if err != nil {
		return oss.ErrPreconditionFailed
	}
	if err := c.Memory.PutObject(ctx, key, mutate(current)); err != nil {
		return err
	}
	return oss.ErrPreconditionFailed
}

func (c *conflictInjectorOSS) injectedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.injected
}

// newDualTestHandler builds a ProjectHandler on a fake k8s client holding
// the given Team CRs, backed by the given StorageClient.
func newDualTestHandler(t *testing.T, o oss.StorageClient, teams ...*v1beta1.Team) *ProjectHandler {
	t.Helper()
	objs := make([]k8sruntime.Object, 0, len(teams))
	for _, tm := range teams {
		objs = append(objs, tm)
	}
	k8s := fake.NewClientBuilder().WithScheme(newProjectTestScheme(t)).WithRuntimeObjects(objs...).Build()
	return NewProjectHandler(k8s, "default", o)
}

// installR1Backend swaps the handler task-state seam to r1TaskStateBackend
// over the fake service, keeping the same StorageClient for the blob face
// (and for the handler direct-OSS reads — which is exactly the point of
// the matrix: the seam is the only thing that changes).
func installR1Backend(t *testing.T, h *ProjectHandler, svc *fakeR1Service, sc oss.StorageClient) {
	t.Helper()
	cl, err := taskforge.NewClient(svc.URL(), "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	h.taskState = newR1TaskStateBackend(&R1Dependencies{Client: cl, Audience: "agentteams-service"}, sc)
}

// seedSvcFromStore seeds a fake-service row from an OSS document so the
// service-side record and the file-side record start from the same
// protocol document.
func seedSvcFromStore(t *testing.T, svc *fakeR1Service, store *ossfake.Memory, key, id string) {
	t.Helper()
	data, err := store.GetObject(t.Context(), key)
	if err != nil {
		t.Fatalf("seedSvcFromStore: %s: %v", key, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("seedSvcFromStore: %s: %v", key, err)
	}
	svc.seedDocument(id, doc, 1)
}

// readTaskDocFromStore returns the protocol document stored at key.
func readTaskDocFromStore(t *testing.T, store *ossfake.Memory, key string) map[string]any {
	t.Helper()
	data, err := store.GetObject(t.Context(), key)
	if err != nil {
		t.Fatalf("readTaskDocFromStore: %s: %v", key, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("readTaskDocFromStore: %s: %v", key, err)
	}
	return doc
}

func historyLen(doc map[string]any) int {
	h, _ := doc["history"].([]any)
	return len(h)
}

// mutateSyncSeq99 lands the canonical concurrent writer: it adds
// sync_seq=99 to the current document without changing its status.
func mutateSyncSeq99(data []byte) []byte {
	var doc map[string]any
	_ = json.Unmarshal(data, &doc)
	doc["sync_seq"] = 99.0
	out, _ := json.Marshal(doc)
	return out
}

// ---------------------------------------------------------------------------
// Case 1+2: begin (assigned -> in_progress ACK commit)
// ---------------------------------------------------------------------------

type beginOutcome struct {
	code      int
	body      string
	status    string
	spec      string
	version   string
	conflicts int
	finalDoc  map[string]any
}

// runBeginTask runs BeginTask against one backend. When armConflict is set,
// one concurrent writer landing sync_seq=99 is armed on the task key before
// the operation starts.
func runBeginTask(t *testing.T, backend string, armConflict bool) beginOutcome {
	t.Helper()
	store := ossfake.NewMemory()
	doc := taskMeta(map[string]any{
		"status":      "assigned",
		"assigned_to": "dev",
		"task_kind":   "execution",
		"team_id":     "alpha-team",
		"project_id":  "",
		"execution": map[string]any{
			"generation":  1,
			"instance_id": "instance-1",
			"process_id":  "process-1",
			"state":       "active",
		},
	})
	putTask(store, dualBeginKey, doc)
	if err := store.PutObject(t.Context(), dualBeginSpecKey, []byte("Produce the dual-backend report.\n")); err != nil {
		t.Fatal(err)
	}

	var (
		o        oss.StorageClient
		svc      *fakeR1Service
		injector *conflictInjectorOSS
	)
	if backend == "file" {
		if armConflict {
			injector = newConflictInjectorOSS(t, store)
			injector.arm(dualBeginKey, mutateSyncSeq99)
		}
		o = &mcLikeOSS{Memory: store}
		if injector != nil {
			o = injector
		}
	} else {
		o = &mcLikeOSS{Memory: store}
		svc = newFakeR1Service(t)
		svc.seedDocument("t1", doc, 1)
		if armConflict {
			svc.armConflict("t1", func(d map[string]any) map[string]any {
				d["sync_seq"] = 99.0
				return d
			})
		}
	}
	h := newDualTestHandler(t, o, team("alpha-team"))
	h.recovery = NewTaskRecoveryHandler(h, ServerDeps{})
	h.recovery.instance = func(context.Context, *authpkg.CallerIdentity) (string, string, error) {
		return "instance-1", "qwenpaw", nil
	}
	if svc != nil {
		installR1Backend(t, h, svc, o)
	}

	caller := &authpkg.CallerIdentity{Role: authpkg.RoleWorker, Username: "dev", Team: "alpha-team"}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/begin?team=alpha-team", nil)
	r.SetPathValue("id", "t1")
	r.Header.Set("X-AgentTeams-Process-ID", "process-1")
	w := httptest.NewRecorder()
	h.BeginTask(w, withCaller(r, caller))

	out := beginOutcome{code: w.Code, body: w.Body.String()}
	var res struct {
		Version string `json:"version"`
		Task    struct {
			Status string `json:"status"`
			Spec   string `json:"spec"`
		} `json:"task"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	out.version = res.Version
	out.status = res.Task.Status
	out.spec = res.Task.Spec
	if svc != nil {
		out.finalDoc = svc.doc("t1")
		out.conflicts = svc.conflictCount("t1")
	} else {
		out.finalDoc = readTaskDocFromStore(t, store, dualBeginKey)
		if injector != nil {
			out.conflicts = injector.injectedCount()
		}
	}
	return out
}

func TestTaskProtocolBegin_DualBackend(t *testing.T) {
	fileSide := runBeginTask(t, "file", false)
	r1Side := runBeginTask(t, "r1", false)

	if fileSide.code != http.StatusOK || r1Side.code != http.StatusOK {
		t.Fatalf("begin status parity broken: file=%d %s / r1=%d %s",
			fileSide.code, fileSide.body, r1Side.code, r1Side.body)
	}
	if fileSide.status != "in_progress" || r1Side.status != "in_progress" {
		t.Fatalf("begin response task.status parity broken: file=%q r1=%q",
			fileSide.status, r1Side.status)
	}
	if fileSide.spec != "Produce the dual-backend report.\n" || fileSide.spec != r1Side.spec {
		t.Fatalf("begin response spec parity broken: file=%q r1=%q",
			fileSide.spec, r1Side.spec)
	}
	if fileSide.version == "" || fileSide.version != r1Side.version {
		t.Fatalf("begin response version-token parity broken: file=%q r1=%q",
			fileSide.version, r1Side.version)
	}
	if fileSide.finalDoc["status"] != "in_progress" || r1Side.finalDoc["status"] != "in_progress" {
		t.Fatalf("final status parity broken: file=%v r1=%v",
			fileSide.finalDoc["status"], r1Side.finalDoc["status"])
	}
	if historyLen(fileSide.finalDoc) != 1 || historyLen(r1Side.finalDoc) != 1 {
		t.Fatalf("final history parity broken (want exactly one ack_task entry each): file=%d r1=%d",
			historyLen(fileSide.finalDoc), historyLen(r1Side.finalDoc))
	}
}

func TestTaskProtocolBeginConflictReload_DualBackend(t *testing.T) {
	fileSide := runBeginTask(t, "file", true)
	r1Side := runBeginTask(t, "r1", true)

	if fileSide.code != http.StatusOK || r1Side.code != http.StatusOK {
		t.Fatalf("conflict-reload begin status parity broken: file=%d %s / r1=%d %s",
			fileSide.code, fileSide.body, r1Side.code, r1Side.body)
	}
	// Exactly one CAS failure per side, then reload-and-succeed.
	if fileSide.conflicts != 1 {
		t.Fatalf("file side: want exactly 1 injected CAS conflict, got %d", fileSide.conflicts)
	}
	if r1Side.conflicts != 1 {
		t.Fatalf("r1 side: want exactly 1 service CAS conflict, got %d", r1Side.conflicts)
	}
	if fileSide.status != "in_progress" || r1Side.status != "in_progress" {
		t.Fatalf("conflict-reload task.status parity broken: file=%q r1=%q",
			fileSide.status, r1Side.status)
	}
	if fileSide.finalDoc["status"] != "in_progress" || r1Side.finalDoc["status"] != "in_progress" {
		t.Fatalf("conflict-reload final status parity broken: file=%v r1=%v",
			fileSide.finalDoc["status"], r1Side.finalDoc["status"])
	}
	// The concurrent write must survive the reload on both backends.
	if fileSide.finalDoc["sync_seq"] != 99.0 || r1Side.finalDoc["sync_seq"] != 99.0 {
		t.Fatalf("concurrent write must survive the reload: file=%v r1=%v",
			fileSide.finalDoc["sync_seq"], r1Side.finalDoc["sync_seq"])
	}
	if historyLen(fileSide.finalDoc) != 1 || historyLen(r1Side.finalDoc) != 1 {
		t.Fatalf("conflict-reload history parity broken: file=%d r1=%d",
			historyLen(fileSide.finalDoc), historyLen(r1Side.finalDoc))
	}
}

// ---------------------------------------------------------------------------
// Case 3: complete (main task completion commit) — parity after the S4(D5)
// fix (was DIVERGENCE-1, pinned pre-fix)
// ---------------------------------------------------------------------------

// TestTaskProtocolComplete_DualBackend pins the headline behavioural fix
// between the backends: the file backend accepts the content-CAS commit
// (in_progress -> completed) and completes the task; the R1 service meta
// path rejects in_progress -> completed (NOT a contract edge of the
// service 9-state machine — service task_meta_commit.go + state.go), and
// r1TaskStateBackend routes that rejection to the service-side complete
// action (the completion authority per the S4(D5) ruling; the report rides
// the row's result fields) followed by the document residual commit.
// Both sides complete the task identically.
func TestTaskProtocolComplete_DualBackend(t *testing.T) {
	// -- file side: content-CAS commit accepts in_progress -> completed.
	{
		h, _, leader := taskCompleteFixture(t)
		w := callTaskComplete(h, leader, "Verified final result.")
		if w.Code != http.StatusOK {
			t.Fatalf("file-backend complete (baseline): got %d %s, want 200", w.Code, w.Body.String())
		}
		var res struct {
			Task struct {
				Status string `json:"status"`
			} `json:"task"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		if res.Task.Status != "completed" {
			t.Fatalf("file-backend complete baseline: status=%q, want completed", res.Task.Status)
		}
	}

	// -- r1 side: parity after the S4(D5) fix. The plain seam commit hits
	// the service state-machine rejection (flat 409 {"code":"conflict"},
	// "no legal edge in_progress -> completed"), and r1TaskStateBackend
	// routes that rejection to the service-side complete action (report
	// from the document's summary field) followed by the residual document
	// commit against the post-action row version. The task completes
	// exactly like the file side.
	{
		h, store, leader := taskCompleteFixture(t)
		svc := newFakeR1Service(t)
		seedSvcFromStore(t, svc, store, dualCompleteKey, "main")
		seedSvcFromStore(t, svc, store, dualCompleteChild, "t1")
		installR1Backend(t, h, svc, store)
		w := callTaskComplete(h, leader, "Verified final result.")
		if w.Code != http.StatusOK {
			t.Fatalf("r1-backend complete: got %d %s, want 200 (S4(D5) fix: complete action + residual commit)", w.Code, w.Body.String())
		}
		var res struct {
			Task struct {
				Status string `json:"status"`
			} `json:"task"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		if res.Task.Status != "completed" {
			t.Fatalf("r1-backend complete: response status=%q, want completed", res.Task.Status)
		}
		if got := svc.statusOf("main"); got != "completed" {
			t.Fatalf("r1 row must be completed after the complete action: %q", got)
		}
		// Seed version 1 + complete action (version 2) + residual commit
		// (version 3).
		if got := svc.versionOf("main"); got != 3 {
			t.Fatalf("r1 row version = %d, want 3 (complete action + residual commit)", got)
		}
		if got := svc.reportOf("main"); got != "Verified final result." {
			t.Fatalf("r1 row result report = %q, want the document summary field", got)
		}
		// The plain meta commit was rejected exactly once (edge rejection),
		// then accepted once (residual, status unchanged).
		if got := svc.statusCount("main", http.StatusConflict); got != 1 {
			t.Fatalf("want exactly 1 edge-rejected PUT attempt, got %d", got)
		}
	}
}

// ---------------------------------------------------------------------------
// Case 4: cancel (main task cancellation fence + child projection)
// ---------------------------------------------------------------------------

type cancelOutcome struct {
	code       int
	body       string
	status     string
	receiptID  string
	projection string
	conflicts  int
	finalMain  map[string]any
	finalChild map[string]any
}

func runCancelMainTask(t *testing.T, backend string, armConflict bool) cancelOutcome {
	t.Helper()
	store := ossfake.NewMemory()
	mainDoc := map[string]any{
		"task_id":   "main",
		"task_kind": "main",
		"team_id":   "alpha-team",
		"status":    "in_progress",
		"tasks":     []map[string]any{{"task_id": "t1", "assigned_to": "dev", "status": "in_progress"}},
	}
	childDoc := map[string]any{
		"task_id":      "t1",
		"main_task_id": "main",
		"task_kind":    "execution",
		"team_id":      "alpha-team",
		"status":       "in_progress",
		"assigned_to":  "dev",
		"project_id":   "",
	}
	putTask(store, dualCancelMainKey, mainDoc)
	putTask(store, dualCancelChildKey, childDoc)

	var (
		o        oss.StorageClient
		svc      *fakeR1Service
		injector *conflictInjectorOSS
	)
	if backend == "file" {
		if armConflict {
			injector = newConflictInjectorOSS(t, store)
			injector.arm(dualCancelMainKey, mutateSyncSeq99)
		}
		o = &mcLikeOSS{Memory: store}
		if injector != nil {
			o = injector
		}
	} else {
		o = &mcLikeOSS{Memory: store}
		svc = newFakeR1Service(t)
		svc.seedDocument("main", mainDoc, 1)
		svc.seedDocument("t1", childDoc, 1)
		if armConflict {
			svc.armConflict("main", func(d map[string]any) map[string]any {
				d["sync_seq"] = 99.0
				return d
			})
		}
	}
	h := newDualTestHandler(t, o, team("alpha-team"))
	if svc != nil {
		installR1Backend(t, h, svc, o)
	}

	// An admin caller is a decision authority and skips the Team-Leader
	// K8s ownership check, so the cancel path is pure protocol on both sides.
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleAdmin, Username: "admin"}
	reqBody, _ := json.Marshal(map[string]string{"reason": "budget exhausted"})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/main/cancel?team=alpha-team", strings.NewReader(string(reqBody)))
	r.SetPathValue("id", "main")
	w := httptest.NewRecorder()
	h.CancelMainTask(w, withCaller(r, caller))

	out := cancelOutcome{code: w.Code, body: w.Body.String()}
	var res struct {
		Task struct {
			Status string `json:"status"`
		} `json:"task"`
		Cancellation struct {
			ID string `json:"id"`
		} `json:"cancellation"`
		Projection string `json:"projection"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	out.status = res.Task.Status
	out.receiptID = res.Cancellation.ID
	out.projection = res.Projection
	if svc != nil {
		out.finalMain = svc.doc("main")
		out.finalChild = svc.doc("t1")
		out.conflicts = svc.conflictCount("main")
	} else {
		out.finalMain = readTaskDocFromStore(t, store, dualCancelMainKey)
		out.finalChild = readTaskDocFromStore(t, store, dualCancelChildKey)
		if injector != nil {
			out.conflicts = injector.injectedCount()
		}
	}
	return out
}

func TestTaskProtocolCancel_DualBackend(t *testing.T) {
	fileSide := runCancelMainTask(t, "file", false)
	r1Side := runCancelMainTask(t, "r1", false)

	if fileSide.code != http.StatusOK || r1Side.code != http.StatusOK {
		t.Fatalf("cancel status parity broken: file=%d %s / r1=%d %s",
			fileSide.code, fileSide.body, r1Side.code, r1Side.body)
	}
	if fileSide.status != "cancelled" || r1Side.status != "cancelled" {
		t.Fatalf("cancel response task.status parity broken: file=%q r1=%q",
			fileSide.status, r1Side.status)
	}
	// The receipt ID is sha256([team, id, actor, reason]) — deterministic,
	// so it must be byte-identical on both backends.
	if fileSide.receiptID == "" || fileSide.receiptID != r1Side.receiptID {
		t.Fatalf("cancellation receipt-id parity broken: file=%q r1=%q",
			fileSide.receiptID, r1Side.receiptID)
	}
	if fileSide.projection != "applied" || r1Side.projection != "applied" {
		t.Fatalf("cancellation projection parity broken: file=%q r1=%q",
			fileSide.projection, r1Side.projection)
	}
	if fileSide.finalMain["status"] != "cancelled" || r1Side.finalMain["status"] != "cancelled" {
		t.Fatalf("final main status parity broken: file=%v r1=%v",
			fileSide.finalMain["status"], r1Side.finalMain["status"])
	}
	if fileSide.finalChild["status"] != "cancelled" || r1Side.finalChild["status"] != "cancelled" {
		t.Fatalf("final child status parity broken: file=%v r1=%v",
			fileSide.finalChild["status"], r1Side.finalChild["status"])
	}
	// The receipt must be present on both final documents with the same
	// reason.
	fileReceipt, fileOK := fileSide.finalMain["task_cancellation"].(map[string]any)
	r1Receipt, r1OK := r1Side.finalMain["task_cancellation"].(map[string]any)
	if !fileOK || !r1OK || fileReceipt["reason"] != "budget exhausted" || r1Receipt["reason"] != "budget exhausted" {
		t.Fatalf("cancellation receipt parity broken: file=%v r1=%v", fileSide.finalMain["task_cancellation"], r1Side.finalMain["task_cancellation"])
	}
	// DIVERGENCE-5 (pinned): cancel_reason / cancelled_at are service TYPED
	// columns but are NOT part of the r1 reconstruction overlay (8 typed
	// fields), so the r1 ReadTask document lacks the keys while the file
	// document keeps them. The receipt above carries the reason on both
	// sides, which is why the response still shows parity.
	if fileSide.finalMain["cancel_reason"] != "budget exhausted" {
		t.Fatalf("file main doc must carry cancel_reason: %v", fileSide.finalMain["cancel_reason"])
	}
	if _, has := r1Side.finalMain["cancel_reason"]; has {
		t.Fatalf("DIVERGENCE-5: r1 reconstructed doc unexpectedly carries cancel_reason: %v", r1Side.finalMain["cancel_reason"])
	}
}

func TestTaskProtocolCancelConflictReload_DualBackend(t *testing.T) {
	fileSide := runCancelMainTask(t, "file", true)
	r1Side := runCancelMainTask(t, "r1", true)

	if fileSide.code != http.StatusOK || r1Side.code != http.StatusOK {
		t.Fatalf("conflict-reload cancel status parity broken: file=%d %s / r1=%d %s",
			fileSide.code, fileSide.body, r1Side.code, r1Side.body)
	}
	if fileSide.conflicts != 1 {
		t.Fatalf("file side: want exactly 1 injected CAS conflict, got %d", fileSide.conflicts)
	}
	if r1Side.conflicts != 1 {
		t.Fatalf("r1 side: want exactly 1 service CAS conflict, got %d", r1Side.conflicts)
	}
	if fileSide.status != "cancelled" || r1Side.status != "cancelled" {
		t.Fatalf("conflict-reload cancel status parity broken: file=%q r1=%q",
			fileSide.status, r1Side.status)
	}
	if fileSide.receiptID == "" || fileSide.receiptID != r1Side.receiptID {
		t.Fatalf("conflict-reload receipt-id parity broken: file=%q r1=%q",
			fileSide.receiptID, r1Side.receiptID)
	}
	if fileSide.finalMain["status"] != "cancelled" || r1Side.finalMain["status"] != "cancelled" {
		t.Fatalf("conflict-reload final main status parity broken: file=%v r1=%v",
			fileSide.finalMain["status"], r1Side.finalMain["status"])
	}
	if fileSide.finalChild["status"] != "cancelled" || r1Side.finalChild["status"] != "cancelled" {
		t.Fatalf("conflict-reload final child status parity broken: file=%v r1=%v",
			fileSide.finalChild["status"], r1Side.finalChild["status"])
	}
	if fileSide.finalMain["sync_seq"] != 99.0 || r1Side.finalMain["sync_seq"] != 99.0 {
		t.Fatalf("concurrent write must survive the reload: file=%v r1=%v",
			fileSide.finalMain["sync_seq"], r1Side.finalMain["sync_seq"])
	}
}

// ---------------------------------------------------------------------------
// Case 6: create main task (create-if-absent path) — parity after the S5
// fix (was DIVERGENCE-2, pinned pre-fix)
// ---------------------------------------------------------------------------

// TestTaskProtocolCreateMainTask_DualBackend pins the seam-surface fix on
// the create path: pre-fix the handler confirmed the write DIRECTLY on
// h.oss (StatMeta) instead of through the seam — under pure-r1 the
// service row was created but the OSS object never appeared, so the
// confirmation failed and the handler returned 500 even though the
// service-side create worked. Post-fix the response ETag is the version
// token the seam itself reports (file: content ETag, r1: the created
// row's tasks.version) and both sides return 200.
func runCreateMainTask(t *testing.T, backend string) (int, string, *fakeR1Service, *ossfake.Memory) {
	t.Helper()
	store := ossfake.NewMemory()
	h := newDualTestHandler(t, &mcLikeOSS{Memory: store}, team("alpha-team"))
	var svc *fakeR1Service
	if backend == "r1" {
		svc = newFakeR1Service(t)
		installR1Backend(t, h, svc, &mcLikeOSS{Memory: store})
	}
	bodyBytes, _ := json.Marshal(map[string]any{
		"task_id":   "main2",
		"task_kind": "main",
		"team_id":   "alpha-team",
		"status":    "planned",
		"title":     "Dual backend matrix",
		"spec":      "Prove the same protocol test passes on both storage backends.",
		"tasks":     []map[string]any{},
	})
	r := httptest.NewRequest(http.MethodPut, "/api/v1/tasks/main2/meta?team=alpha-team", strings.NewReader(string(bodyBytes)))
	r.SetPathValue("id", "main2")
	r.Header.Set("If-None-Match", "*")
	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha-team"}
	w := httptest.NewRecorder()
	h.PutTaskMeta(w, withCaller(r, caller))
	return w.Code, w.Body.String(), svc, store
}

func TestTaskProtocolCreateMainTask_DualBackend(t *testing.T) {
	fileCode, fileBody, _, fileStore := runCreateMainTask(t, "file")
	if fileCode != http.StatusOK {
		t.Fatalf("file-backend create-main-task (baseline): got %d %s, want 200", fileCode, fileBody)
	}
	if _, err := fileStore.GetObject(t.Context(), dualCreateKey); err != nil {
		t.Fatalf("file main-task object must exist after create: %v", err)
	}
	fileDoc := readTaskDocFromStore(t, fileStore, dualCreateKey)
	if fileDoc["task_id"] != "main2" || fileDoc["status"] != "planned" {
		t.Fatalf("file main-task doc wrong after create: %v", fileDoc)
	}

	r1Code, r1Body, svc, r1Store := runCreateMainTask(t, "r1")
	if r1Code != http.StatusOK {
		t.Fatalf("r1-backend create-main-task: got %d %s, want 200 (S5-fix: response ETag from the seam, not an OSS read-back)", r1Code, r1Body)
	}
	// The response ETag is the seam version token: the service version of
	// the created row ("1" for a fresh row).
	if !strings.Contains(r1Body, "\"etag\":\"1\"") {
		t.Fatalf("r1-backend create-main-task response must carry the seam version token etag=1: %s", r1Body)
	}
	if !svc.exists("main2") || svc.statusOf("main2") != "planned" || svc.versionOf("main2") != 1 {
		t.Fatalf("service row must be created (status=planned version=1): exists=%v status=%q version=%d",
			svc.exists("main2"), svc.statusOf("main2"), svc.versionOf("main2"))
	}
	if _, err := r1Store.GetObject(t.Context(), dualCreateKey); err == nil {
		t.Fatalf("pure-r1 create must leave no OSS object (the seam never writes OSS for meta)")
	}
}

// TestTaskProtocolCreateMainTaskConflict_DualBackend is TRUE parity on
// pure sides: when a record already exists (file: OSS object; r1: service
// row), the create-if-absent path must 409 with the standard conflict body
// on both backends.
func TestTaskProtocolCreateMainTaskConflict_DualBackend(t *testing.T) {
	mainDoc := map[string]any{
		"task_id":   "main2",
		"task_kind": "main",
		"team_id":   "alpha-team",
		"status":    "planned",
		"title":     "Existing main task",
		"tasks":     []map[string]any{},
	}

	fileStore := ossfake.NewMemory()
	putTask(fileStore, dualCreateKey, mainDoc)
	fh := newDualTestHandler(t, &mcLikeOSS{Memory: fileStore}, team("alpha-team"))

	r1Store := ossfake.NewMemory()
	rh := newDualTestHandler(t, &mcLikeOSS{Memory: r1Store}, team("alpha-team"))
	r1Svc := newFakeR1Service(t)
	r1Svc.seedDocument("main2", mainDoc, 1)
	installR1Backend(t, rh, r1Svc, &mcLikeOSS{Memory: r1Store})

	caller := &authpkg.CallerIdentity{Role: authpkg.RoleTeamLeader, Username: "lead-cr", Team: "alpha-team"}
	doCreate := func(h *ProjectHandler) *httptest.ResponseRecorder {
		bodyBytes, _ := json.Marshal(mainDoc)
		r := httptest.NewRequest(http.MethodPut, "/api/v1/tasks/main2/meta?team=alpha-team", strings.NewReader(string(bodyBytes)))
		r.SetPathValue("id", "main2")
		r.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.PutTaskMeta(w, withCaller(r, caller))
		return w
	}

	fw := doCreate(fh)
	rw := doCreate(rh)
	if fw.Code != http.StatusConflict || rw.Code != http.StatusConflict {
		t.Fatalf("create-conflict status parity broken: file=%d %s / r1=%d %s",
			fw.Code, fw.Body.String(), rw.Code, rw.Body.String())
	}
	for _, side := range []struct {
		name string
		body string
	}{{"file", fw.Body.String()}, {"r1", rw.Body.String()}} {
		if !strings.Contains(side.body, "project meta changed since the read") {
			t.Fatalf("%s side create-conflict body must be the standard conflict body: %s", side.name, side.body)
		}
	}
}

// ---------------------------------------------------------------------------
// Case 8: version-token semantics (DIVERGENCE-3, informational)
// ---------------------------------------------------------------------------

// TestTaskProtocolVersionTokenSemantics_DualBackend documents that the
// version token is backend-specific and opaque to the protocol handlers:
// the file backend token is the 32-char MD5 ETag of the stored bytes, the
// r1 token is the tasks.version decimal string. Tokens are never
// comparable across backends — and since the S5 fix the response surfaces
// report the seam token verbatim (it is exactly the value the next CAS must
// echo back), so a client feeding an r1 service-version token into a
// file-backend If-Match (or vice versa) would fail its CAS. Pinned here so
// the difference stays visible.
func TestTaskProtocolVersionTokenSemantics_DualBackend(t *testing.T) {
	store := ossfake.NewMemory()
	doc := taskMeta(map[string]any{
		"status":      "assigned",
		"project_id":  "",
		"task_kind":   "execution",
		"assigned_to": "dev",
	})
	putTask(store, dualBeginKey, doc)
	h := newDualTestHandler(t, &mcLikeOSS{Memory: store})

	_, fileToken, err := h.taskState.ReadTask(context.Background(), dualBeginKey)
	if err != nil {
		t.Fatalf("file ReadTask: %v", err)
	}
	if len(fileToken) != 32 {
		t.Fatalf("file version token: got %q, want 32-char MD5 hex", fileToken)
	}

	svc := newFakeR1Service(t)
	svc.seedDocument("t1", doc, 7)
	installR1Backend(t, h, svc, &mcLikeOSS{Memory: store})
	_, r1Token, err := h.taskState.ReadTask(context.Background(), dualBeginKey)
	if err != nil {
		t.Fatalf("r1 ReadTask: %v", err)
	}
	if r1Token != "7" {
		t.Fatalf("r1 version token: got %q, want decimal 7", r1Token)
	}
	if fileToken == r1Token {
		t.Fatalf("version tokens must be backend-specific; both=%q", fileToken)
	}

	r1Doc := svc.doc("t1")
	if r1Doc["task_id"] != "t1" || r1Doc["status"] != "assigned" || r1Doc["assigned_to"] != "dev" {
		t.Fatalf("r1 reconstruction lost protocol fields: %v", r1Doc)
	}
}
