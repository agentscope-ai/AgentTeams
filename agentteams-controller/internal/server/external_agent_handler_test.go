package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	audit "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var extTestNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

type fakeEnsureCall struct {
	username string
	prevent  bool
}

// fakeExternalMatrix implements only the Matrix surface the external-agent
// handler uses. The embedded nil interface makes an unexpected call panic.
type fakeExternalMatrix struct {
	matrix.Client

	mu            sync.Mutex
	ensureCalls   []fakeEnsureCall
	appServiceIDs []string
	invited       []string
	kicked        []string
	adminCmds     []string
	invalidated   []string
	ensureErr     error
	onEnsure      func(matrix.EnsureUserRequest) (*matrix.UserCredentials, error)
	onKick        func(roomID, userID string) error
	onInvite      func(roomID, userID string) error
}

func (f *fakeExternalMatrix) EnsureUser(_ context.Context, req matrix.EnsureUserRequest) (*matrix.UserCredentials, error) {
	f.mu.Lock()
	f.ensureCalls = append(f.ensureCalls, fakeEnsureCall{username: req.Username, prevent: req.PreventPasswordReset})
	onEnsure := f.onEnsure
	ensureErr := f.ensureErr
	f.mu.Unlock()
	if onEnsure != nil {
		return onEnsure(req)
	}
	if ensureErr != nil {
		return nil, ensureErr
	}
	return &matrix.UserCredentials{
		UserID:      "@" + req.Username + ":test",
		AccessToken: "matrix-token-" + req.Username,
		Password:    "matrix-password-" + req.Username,
		Created:     true,
	}, nil
}

func (f *fakeExternalMatrix) EnsureAppServiceUser(_ context.Context, username string) (*matrix.UserCredentials, error) {
	f.mu.Lock()
	f.appServiceIDs = append(f.appServiceIDs, username)
	onEnsure := f.onEnsure
	f.mu.Unlock()
	if onEnsure != nil {
		return onEnsure(matrix.EnsureUserRequest{Username: username})
	}
	return &matrix.UserCredentials{
		UserID:      "@" + username + ":test",
		AccessToken: "as-token-" + username,
	}, nil
}

func (f *fakeExternalMatrix) InviteToRoom(_ context.Context, roomID, userID string) error {
	f.mu.Lock()
	f.invited = append(f.invited, roomID+"|"+userID)
	onInvite := f.onInvite
	f.mu.Unlock()
	if onInvite != nil {
		return onInvite(roomID, userID)
	}
	return nil
}

func (f *fakeExternalMatrix) KickFromRoom(_ context.Context, roomID, userID, _ string) error {
	f.mu.Lock()
	f.kicked = append(f.kicked, roomID+"|"+userID)
	onKick := f.onKick
	f.mu.Unlock()
	if onKick != nil {
		return onKick(roomID, userID)
	}
	return nil
}

func (f *fakeExternalMatrix) AdminCommand(_ context.Context, command string) error {
	f.mu.Lock()
	f.adminCmds = append(f.adminCmds, command)
	f.mu.Unlock()
	return nil
}

func (f *fakeExternalMatrix) InvalidateUserToken(userID string) {
	f.mu.Lock()
	f.invalidated = append(f.invalidated, userID)
	f.mu.Unlock()
}

func (f *fakeExternalMatrix) UserID(localpart string) string {
	return "@" + localpart + ":test"
}

func (f *fakeExternalMatrix) ensureCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ensureCalls)
}

func (f *fakeExternalMatrix) kicks() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.kicked...)
}

func (f *fakeExternalMatrix) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.adminCmds...)
}

func newExternalAgentTestKit(t *testing.T, ac *audit.Client, objs ...client.Object) (*ExternalAgentHandler, client.Client, *fakeExternalMatrix, *httptest.Server) {
	t.Helper()
	hasOwner := false
	for _, obj := range objs {
		if human, ok := obj.(*v1beta1.Human); ok && human.Name == "owner" {
			hasOwner = true
			break
		}
	}
	if !hasOwner {
		objs = append(objs, &v1beta1.Human{
			ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "ns"},
			// The default test owner belongs to the fixture teams used by the
			// exchange/room tests; effective external scope is owner-derived.
			Spec: v1beta1.HumanSpec{DisplayName: "Owner", Username: "owner", PermissionLevel: 2, AccessibleTeams: []string{"team1", "alpha"}},
		})
	}
	scheme := newServerTestScheme(t)
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	mx := &fakeExternalMatrix{}
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/join/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(home.Close)
	h := NewExternalAgentHandler(k8s, "ns", mx, home.URL, false, "admin", ac)
	// Tests issue/exchange more than the production per-IP limit.
	h.rlLimit = 1000
	h.now = func() time.Time { return extTestNow }
	return h, k8s, mx, home
}

func extRequest(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func extCreateAgent(t *testing.T, h *ExternalAgentHandler, name, team, handle string) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]string{"name": name, "team": team, "runtime": "qwenpaw", "role": "assistant", "ownerHuman": "owner"}
	if handle != "" {
		payload["matrixHandle"] = handle
	}
	body, _ := json.Marshal(payload)
	rec := httptest.NewRecorder()
	h.CreateExternalAgent(rec, extRequest(http.MethodPost, "/api/v1/agents", string(body)))
	return rec
}

func extIssueCode(t *testing.T, h *ExternalAgentHandler, agent string, ttlHours int) (string, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := extRequest(http.MethodPost, "/api/v1/agents/"+agent+"/join-codes", fmt.Sprintf(`{"ttlHours":%d}`, ttlHours))
	req.SetPathValue("id", agent)
	h.CreateJoinCode(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue join code: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode join code response: %v", err)
	}
	return out["code"], out["codeId"]
}

func extExchange(t *testing.T, h *ExternalAgentHandler, code string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"code": code})
	rec := httptest.NewRecorder()
	h.ExchangeJoin(rec, extRequest(http.MethodPost, "/api/v1/join", string(body)))
	return rec
}

func extUnbind(t *testing.T, h *ExternalAgentHandler, agent string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := extRequest(http.MethodPost, "/api/v1/agents/"+agent+"/unbind", "{}")
	req.SetPathValue("id", agent)
	h.UnbindAgent(rec, req)
	return rec
}

func extRevokeSelf(t *testing.T, h *ExternalAgentHandler, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := extRequest(http.MethodPost, "/api/v1/join/revoke", "{}")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.RevokeJoin(rec, req)
	return rec
}

func extJoinStatus(t *testing.T, h *ExternalAgentHandler, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := extRequest(http.MethodGet, "/api/v1/join/status", "")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.JoinStatus(rec, req)
	return rec
}

func extAgent(t *testing.T, k8s client.Client, name string) *v1beta1.ExternalAgent {
	t.Helper()
	obj := &v1beta1.ExternalAgent{}
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: name}, obj); err != nil {
		t.Fatalf("get external agent %s: %v", name, err)
	}
	return obj
}

func extDecode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return out
}

func TestExternalAgentCreateValidatesHandleAndUniqueness(t *testing.T) {
	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "human-bob", Namespace: "ns"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Bob", Username: "bob", PermissionLevel: 2},
	}
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-one", Namespace: "ns"},
		Spec:       v1beta1.WorkerSpec{WorkerName: "workerone"},
	}
	h, _, _, _ := newExternalAgentTestKit(t, nil, human, worker)

	if rec := extCreateAgent(t, h, "Bad_Name", "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid name status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extCreateAgent(t, h, "ext-a", "", "Bad Handle!"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid handle status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extCreateAgent(t, h, "ext-a", "", "manager"); rec.Code != http.StatusConflict {
		t.Fatalf("reserved manager handle status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extCreateAgent(t, h, "ext-a", "", "admin"); rec.Code != http.StatusConflict {
		t.Fatalf("reserved admin handle status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extCreateAgent(t, h, "ext-a", "", "bob"); rec.Code != http.StatusConflict {
		t.Fatalf("human handle collision status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extCreateAgent(t, h, "ext-a", "", "workerone"); rec.Code != http.StatusConflict {
		t.Fatalf("worker handle collision status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := extCreateAgent(t, h, "ext-a", "team1", "extahandle")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extCreateAgent(t, h, "ext-b", "", "extahandle"); rec.Code != http.StatusConflict {
		t.Fatalf("external-agent handle collision status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extCreateAgent(t, h, "ext-a", "", "otherhandle"); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate agent name status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestExternalAgentCreateRequiresOwnerAndDelegatedSubset(t *testing.T) {
	owner := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "ns"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Owner", Username: "owner", PermissionLevel: 2, AccessibleTeams: []string{"alpha"}},
	}
	l3 := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "viewer", Namespace: "ns"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Viewer", Username: "viewer", PermissionLevel: 3},
	}
	h, _, _, _ := newExternalAgentTestKit(t, nil, owner, l3)
	create := func(payload map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(payload)
		rec := httptest.NewRecorder()
		h.CreateExternalAgent(rec, extRequest(http.MethodPost, "/api/v1/agents", string(body)))
		return rec
	}
	if rec := create(map[string]any{"name": "ext-a", "team": "alpha", "ownerHuman": "owner"}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "role is required") {
		t.Fatalf("missing role status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := create(map[string]any{"name": "ext-a", "team": "alpha", "role": "assistant"}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ownerHuman is required") {
		t.Fatalf("missing owner status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := create(map[string]any{"name": "ext-a", "ownerHuman": "ghost", "role": "assistant"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown owner status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := create(map[string]any{"name": "ext-a", "ownerHuman": "viewer", "role": "assistant"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("L3 owner status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := create(map[string]any{"name": "ext-a", "ownerHuman": "owner", "role": "assistant", "delegatedTeams": []string{"beta"}}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "subset of the owner's accessible teams") {
		t.Fatalf("non-subset delegation status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A worker belongs to a Team: the team must exist, have a human anchor
	// and list the worker in its authoritative externalAgentMembers roster.
	if rec := create(map[string]any{"name": "ext-a", "role": "worker", "ownerHuman": "owner"}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "team is required for role worker") {
		t.Fatalf("worker without team status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := create(map[string]any{"name": "ext-a", "role": "worker", "team": "missing"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("worker missing team status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := create(map[string]any{
		"name":           "ext-a",
		"role":           "assistant",
		"team":           "alpha",
		"ownerHuman":     "owner",
		"delegatedTeams": []string{"alpha"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid create status=%d body=%s", rec.Code, rec.Body.String())
	}
	out := extDecode(t, rec)
	if out["ownerHuman"] != "owner" || out["role"] != v1beta1.ExternalAgentRoleAssistant {
		t.Fatalf("create response = %v, want ownerHuman=owner and assistant role", out)
	}
	delegated, _ := out["delegatedTeams"].([]any)
	if len(delegated) != 1 || delegated[0] != "alpha" {
		t.Fatalf("delegatedTeams = %v, want [alpha]", out["delegatedTeams"])
	}
}

func TestExternalAgentJoinCodeStatesLimitsAndRevokeAPI(t *testing.T) {
	h, k8s, _, _ := newExternalAgentTestKit(t, nil)
	if rec := extCreateAgent(t, h, "ext-a", "team1", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Missing agent paths must be 404, not 500.
	rec := httptest.NewRecorder()
	req := extRequest(http.MethodPost, "/api/v1/agents/missing/join-codes", `{}`)
	req.SetPathValue("id", "missing")
	h.CreateJoinCode(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("create code for missing agent status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extUnbind(t, h, "missing"); rec.Code != http.StatusNotFound {
		t.Fatalf("unbind missing agent status=%d body=%s", rec.Code, rec.Body.String())
	}

	code, codeID := extIssueCode(t, h, "ext-a", 1)
	if code == "" || codeID == "" {
		t.Fatal("issue join code returned empty code or codeId")
	}
	list := httptest.NewRecorder()
	lreq := extRequest(http.MethodGet, "/api/v1/agents/ext-a/join-codes", "")
	lreq.SetPathValue("id", "ext-a")
	h.ListJoinCodes(list, lreq)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"state":"ISSUED"`) {
		t.Fatalf("list issued code status=%d body=%s", list.Code, list.Body.String())
	}

	// Revoke one code through the administrative API; exchange is then 423.
	revoke := httptest.NewRecorder()
	rreq := extRequest(http.MethodPost, "/api/v1/agents/ext-a/join-codes/"+codeID+"/revoke", "{}")
	rreq.SetPathValue("id", "ext-a")
	rreq.SetPathValue("codeId", codeID)
	h.RevokeJoinCode(revoke, rreq)
	if revoke.Code != http.StatusOK {
		t.Fatalf("revoke code status=%d body=%s", revoke.Code, revoke.Body.String())
	}
	if rec := extExchange(t, h, code); rec.Code != http.StatusLocked {
		t.Fatalf("exchange revoked code status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extAgent(t, k8s, "ext-a").Spec.JoinCodes[0].State; got != v1beta1.JoinCodeStateRevoked {
		t.Fatalf("persisted code state = %q, want REVOKED", got)
	}
	// Revoking the same code is idempotent.
	revoke2 := httptest.NewRecorder()
	rreq2 := extRequest(http.MethodPost, "/api/v1/agents/ext-a/join-codes/"+codeID+"/revoke", "{}")
	rreq2.SetPathValue("id", "ext-a")
	rreq2.SetPathValue("codeId", codeID)
	h.RevokeJoinCode(revoke2, rreq2)
	if revoke2.Code != http.StatusOK {
		t.Fatalf("second revoke status=%d body=%s", revoke2.Code, revoke2.Body.String())
	}

	// Expiry is persisted by list and exchange returns gone.
	expiringCode, expiringID := extIssueCode(t, h, "ext-a", 1)
	h.now = func() time.Time { return extTestNow.Add(2 * time.Hour) }
	list2 := httptest.NewRecorder()
	lreq2 := extRequest(http.MethodGet, "/api/v1/agents/ext-a/join-codes", "")
	lreq2.SetPathValue("id", "ext-a")
	h.ListJoinCodes(list2, lreq2)
	if list2.Code != http.StatusOK || !strings.Contains(list2.Body.String(), `"state":"EXPIRED"`) {
		t.Fatalf("list expired code status=%d body=%s", list2.Code, list2.Body.String())
	}
	if got := extAgent(t, k8s, "ext-a"); got.Spec.JoinCodes[1].CodeID != expiringID || got.Spec.JoinCodes[1].State != v1beta1.JoinCodeStateExpired {
		t.Fatalf("expired code not persisted: %+v", got.Spec.JoinCodes)
	}
	if rec := extExchange(t, h, expiringCode); rec.Code != http.StatusGone {
		t.Fatalf("exchange expired code status=%d body=%s", rec.Code, rec.Body.String())
	}

	// At most five valid codes; revoking one makes room for another.
	h.now = func() time.Time { return extTestNow }
	for i := 0; i < 5; i++ {
		extIssueCode(t, h, "ext-a", 24)
	}
	rec = httptest.NewRecorder()
	req = extRequest(http.MethodPost, "/api/v1/agents/ext-a/join-codes", `{"ttlHours":24}`)
	req.SetPathValue("id", "ext-a")
	h.CreateJoinCode(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("sixth valid code status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Revoke one of the still-valid codes to confirm the count is released.
	latest := extAgent(t, k8s, "ext-a")
	var issuedID string
	for _, jc := range latest.Spec.JoinCodes {
		if jc.State == v1beta1.JoinCodeStateIssued {
			issuedID = jc.CodeID
			break
		}
	}
	if issuedID == "" {
		t.Fatal("expected at least one issued code")
	}
	revoke3 := httptest.NewRecorder()
	rreq3 := extRequest(http.MethodPost, "/api/v1/agents/ext-a/join-codes/"+issuedID+"/revoke", "{}")
	rreq3.SetPathValue("id", "ext-a")
	rreq3.SetPathValue("codeId", issuedID)
	h.RevokeJoinCode(revoke3, rreq3)
	if revoke3.Code != http.StatusOK {
		t.Fatalf("revoke valid code status=%d", revoke3.Code)
	}
	extIssueCode(t, h, "ext-a", 24)
}

func TestExternalAgentExchangeRevokeUnbindLifecycle(t *testing.T) {
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team1", Namespace: "ns"},
		Status:     v1beta1.TeamStatus{TeamRoomID: "!team1:test"},
	}
	h, k8s, mx, _ := newExternalAgentTestKit(t, nil, team)
	if rec := extCreateAgent(t, h, "ext-a", "team1", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, _ := extIssueCode(t, h, "ext-a", 1)
	rec := extExchange(t, h, code)
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange status=%d body=%s", rec.Code, rec.Body.String())
	}
	out := extDecode(t, rec)
	bindingToken, _ := out["bindingToken"].(string)
	if bindingToken == "" {
		t.Fatalf("missing binding token in %s", rec.Body.String())
	}
	matrixOut, _ := out["matrix"].(map[string]any)
	if matrixOut["accessToken"] == "" || matrixOut["password"] == "" {
		t.Fatalf("matrix credentials missing in %s", rec.Body.String())
	}
	rooms, _ := out["rooms"].([]any)
	if len(rooms) != 1 || rooms[0] != "!team1:test" {
		t.Fatalf("rooms = %v, want team room", rooms)
	}
	agent := extAgent(t, k8s, "ext-a")
	if agent.Status.Status != v1beta1.ExternalAgentStatusBound || agent.Status.MatrixUserID != "@ext-a:test" {
		t.Fatalf("agent status after exchange = %+v", agent.Status)
	}
	if agent.Spec.JoinCodes[0].State != v1beta1.JoinCodeStateConsumed || agent.Spec.JoinCodes[0].ConsumedBy != "@ext-a:test" {
		t.Fatalf("join code after exchange = %+v", agent.Spec.JoinCodes[0])
	}
	if len(mx.ensureCalls) != 1 || !mx.ensureCalls[0].prevent {
		t.Fatalf("first bind ensure calls = %+v, want PreventPasswordReset=true", mx.ensureCalls)
	}

	if rec := extJoinStatus(t, h, bindingToken); rec.Code != http.StatusOK {
		t.Fatalf("join status status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extJoinStatus(t, h, "bt-wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extExchange(t, h, code); rec.Code != http.StatusNotFound {
		t.Fatalf("replayed consumed code status=%d body=%s", rec.Code, rec.Body.String())
	}

	// While bound, a fresh code exchange is refused without consuming the code.
	blockedCode, blockedID := extIssueCode(t, h, "ext-a", 1)
	if rec := extExchange(t, h, blockedCode); rec.Code != http.StatusConflict {
		t.Fatalf("exchange while bound status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extAgent(t, k8s, "ext-a"); joinCodeByID(got, blockedID).State != v1beta1.JoinCodeStateIssued {
		t.Fatalf("blocked code should stay ISSUED: %+v", got.Spec.JoinCodes)
	}

	if rec := extUnbind(t, h, "ext-a"); rec.Code != http.StatusOK {
		t.Fatalf("unbind status=%d body=%s", rec.Code, rec.Body.String())
	}
	kicks := mx.kicks()
	if len(kicks) != 1 || kicks[0] != "!team1:test|@ext-a:test" {
		t.Fatalf("kicks = %v, want team room kick", kicks)
	}
	cmds := mx.commands()
	if len(cmds) != 1 || !strings.Contains(cmds[0], "!admin users reset-password @ext-a:test ") {
		t.Fatalf("admin commands = %v, want credential rotation", cmds)
	}
	agent = extAgent(t, k8s, "ext-a")
	if agent.Status.Status != v1beta1.ExternalAgentStatusUnbound || agent.Status.BindingTokenHash != "" || len(agent.Status.RoomIDs) != 0 {
		t.Fatalf("agent status after unbind = %+v", agent.Status)
	}
	if agent.Status.MatrixUserID != "@ext-a:test" {
		t.Fatalf("unbind should keep the Matrix identity, got %q", agent.Status.MatrixUserID)
	}
	if joinCodeByID(agent, blockedID).State != v1beta1.JoinCodeStateRevoked {
		t.Fatalf("unused code should be REVOKED after unbind: %+v", agent.Spec.JoinCodes)
	}
	if rec := extJoinStatus(t, h, bindingToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("binding token after unbind status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Unbind is idempotent and re-binding reuses the identity without a reset
	// takeover guard (the agent already owns the Matrix account).
	if rec := extUnbind(t, h, "ext-a"); rec.Code != http.StatusOK {
		t.Fatalf("second unbind status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(mx.kicks()) != 1 {
		t.Fatalf("second unbind should not kick again, got %v", mx.kicks())
	}
	rebindCode, _ := extIssueCode(t, h, "ext-a", 1)
	rec = extExchange(t, h, rebindCode)
	if rec.Code != http.StatusOK {
		t.Fatalf("rebind status=%d body=%s", rec.Code, rec.Body.String())
	}
	reboundToken, _ := extDecode(t, rec)["bindingToken"].(string)
	if reboundToken == "" || reboundToken == bindingToken {
		t.Fatalf("rebind token = %q, want a fresh token", reboundToken)
	}
	if len(mx.ensureCalls) != 2 || mx.ensureCalls[1].prevent {
		t.Fatalf("rebind ensure calls = %+v, want second call with PreventPasswordReset=false", mx.ensureCalls)
	}
	if rec := extJoinStatus(t, h, bindingToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old binding token after rebind status=%d", rec.Code)
	}
	if rec := extJoinStatus(t, h, reboundToken); rec.Code != http.StatusOK {
		t.Fatalf("new binding token status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Self-revoke also revokes credentials and outstanding codes.
	unusedCode, unusedID := extIssueCode(t, h, "ext-a", 1)
	if rec := extRevokeSelf(t, h, reboundToken); rec.Code != http.StatusOK {
		t.Fatalf("self revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	agent = extAgent(t, k8s, "ext-a")
	if agent.Status.Status != v1beta1.ExternalAgentStatusRevoked || agent.Status.BindingTokenHash != "" {
		t.Fatalf("agent after self revoke = %+v", agent.Status)
	}
	if joinCodeByID(agent, unusedID).State != v1beta1.JoinCodeStateRevoked {
		t.Fatalf("unused code after self revoke = %+v", joinCodeByID(agent, unusedID))
	}
	if rec := extExchange(t, h, unusedCode); rec.Code != http.StatusLocked {
		t.Fatalf("exchange revoked-unused code status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := extRevokeSelf(t, h, reboundToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("second self revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestExternalAgentExchangeFailureRollsBackAndRetries(t *testing.T) {
	h, k8s, mx, _ := newExternalAgentTestKit(t, nil)
	if rec := extCreateAgent(t, h, "ext-a", "", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, codeID := extIssueCode(t, h, "ext-a", 1)
	mx.mu.Lock()
	mx.ensureErr = fmt.Errorf("homeserver unavailable")
	mx.mu.Unlock()

	rec := extExchange(t, h, code)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed provisioning status=%d body=%s", rec.Code, rec.Body.String())
	}
	agent := extAgent(t, k8s, "ext-a")
	if agent.Spec.JoinCodes[0].State != v1beta1.JoinCodeStateIssued {
		t.Fatalf("code after failed provisioning = %+v, want ISSUED", agent.Spec.JoinCodes[0])
	}
	if agent.Spec.JoinCodes[0].CodeID != codeID {
		t.Fatalf("code id changed: %q", agent.Spec.JoinCodes[0].CodeID)
	}
	if agent.Status.ExchangeCodeID != "" || agent.Status.ExchangeStartedAt != "" {
		t.Fatalf("pending claim not cleared: %+v", agent.Status)
	}
	if agent.Status.Status != v1beta1.ExternalAgentStatusUnbound {
		t.Fatalf("status = %q, want unbound", agent.Status.Status)
	}

	mx.mu.Lock()
	mx.ensureErr = nil
	mx.mu.Unlock()
	rec = extExchange(t, h, code)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry with same code status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extAgent(t, k8s, "ext-a"); got.Spec.JoinCodes[0].State != v1beta1.JoinCodeStateConsumed {
		t.Fatalf("code after retry = %+v", got.Spec.JoinCodes[0])
	}
}

func TestExternalAgentConcurrentExchangesBindOnce(t *testing.T) {
	h, k8s, mx, _ := newExternalAgentTestKit(t, nil)
	if rec := extCreateAgent(t, h, "ext-a", "", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	codeOne, _ := extIssueCode(t, h, "ext-a", 1)
	codeTwo, _ := extIssueCode(t, h, "ext-a", 1)

	var wg sync.WaitGroup
	results := make([]int, 2)
	wg.Add(2)
	for i, code := range []string{codeOne, codeTwo} {
		go func(i int, code string) {
			defer wg.Done()
			results[i] = extExchange(t, h, code).Code
		}(i, code)
	}
	wg.Wait()
	successes := 0
	for _, status := range results {
		if status == http.StatusOK {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent exchange statuses = %v, want exactly one 200", results)
	}
	if mx.ensureCount() != 1 {
		t.Fatalf("ensure user calls = %d, want 1", mx.ensureCount())
	}
	if got := extAgent(t, k8s, "ext-a"); got.Status.Status != v1beta1.ExternalAgentStatusBound {
		t.Fatalf("agent status = %q, want bound", got.Status.Status)
	}
}

func TestExternalAgentConcurrentSameCodeConsumesOnce(t *testing.T) {
	h, k8s, mx, _ := newExternalAgentTestKit(t, nil)
	if rec := extCreateAgent(t, h, "ext-a", "", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, _ := extIssueCode(t, h, "ext-a", 1)
	var wg sync.WaitGroup
	results := make([]int, 4)
	wg.Add(4)
	for i := 0; i < 4; i++ {
		go func(i int) {
			defer wg.Done()
			results[i] = extExchange(t, h, code).Code
		}(i)
	}
	wg.Wait()
	successes := 0
	for _, status := range results {
		if status == http.StatusOK {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("same-code concurrent statuses = %v, want exactly one 200", results)
	}
	if mx.ensureCount() != 1 {
		t.Fatalf("ensure user calls = %d, want 1", mx.ensureCount())
	}
	agent := extAgent(t, k8s, "ext-a")
	if agent.Spec.JoinCodes[0].State != v1beta1.JoinCodeStateConsumed {
		t.Fatalf("code state = %q", agent.Spec.JoinCodes[0].State)
	}
}

func TestExternalAgentConcurrentCreateSameHandle(t *testing.T) {
	h, _, _, _ := newExternalAgentTestKit(t, nil)
	results := make([]int, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i, name := range []string{"ext-one", "ext-two"} {
		go func(i int, name string) {
			defer wg.Done()
			results[i] = extCreateAgent(t, h, name, "", "sharedhandle").Code
		}(i, name)
	}
	wg.Wait()
	created := 0
	conflicts := 0
	for _, status := range results {
		switch status {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		}
	}
	if created != 1 || conflicts != 1 {
		t.Fatalf("concurrent create statuses = %v, want one 201 and one 409", results)
	}
}

func TestExternalAgentRebindExpiredBindingAndHandleRecheck(t *testing.T) {
	h, k8s, _, _ := newExternalAgentTestKit(t, nil)
	if rec := extCreateAgent(t, h, "ext-a", "", "extahandle"); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, _ := extIssueCode(t, h, "ext-a", 1)
	rec := extExchange(t, h, code)
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange status=%d body=%s", rec.Code, rec.Body.String())
	}
	firstToken, _ := extDecode(t, rec)["bindingToken"].(string)

	// Bindings expire after 720h; a new code may then re-bind.
	h.now = func() time.Time { return extTestNow.Add(721 * time.Hour) }
	secondCode, _ := extIssueCode(t, h, "ext-a", 1)
	rec = extExchange(t, h, secondCode)
	if rec.Code != http.StatusOK {
		t.Fatalf("rebind after expiry status=%d body=%s", rec.Code, rec.Body.String())
	}
	secondToken, _ := extDecode(t, rec)["bindingToken"].(string)
	if secondToken == "" || secondToken == firstToken {
		t.Fatalf("expired rebind token = %q", secondToken)
	}
	if rec := extJoinStatus(t, h, firstToken); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old token after expiry rebind status=%d", rec.Code)
	}

	// A handle that becomes owned by another identity after agent creation
	// is rejected at exchange time, before the code is consumed.
	thirdCode, thirdID := extIssueCode(t, h, "ext-a", 1)
	human := &v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "late-human", Namespace: "ns"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Late", Username: "extahandle", PermissionLevel: 2},
	}
	if err := k8s.Create(context.Background(), human); err != nil {
		t.Fatalf("create late human: %v", err)
	}
	if rec := extExchange(t, h, thirdCode); rec.Code != http.StatusConflict {
		t.Fatalf("handle collision at exchange status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extAgent(t, k8s, "ext-a"); joinCodeByID(got, thirdID).State != v1beta1.JoinCodeStateIssued {
		t.Fatalf("conflicting exchange must not consume code: %+v", got.Spec.JoinCodes)
	}
}

func TestExternalAgentAuditRecordsOnlyRedactedDetails(t *testing.T) {
	sc := ossfake.NewMemory()
	ac := audit.NewClient(sc)
	h, _, _, _ := newExternalAgentTestKit(t, ac)
	if rec := extCreateAgent(t, h, "ext-a", "", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, codeID := extIssueCode(t, h, "ext-a", 1)
	exchange := extExchange(t, h, code)
	if exchange.Code != http.StatusOK {
		t.Fatalf("exchange status=%d body=%s", exchange.Code, exchange.Body.String())
	}
	bindingToken, _ := extDecode(t, exchange)["bindingToken"].(string)
	if rec := extUnbind(t, h, "ext-a"); rec.Code != http.StatusOK {
		t.Fatalf("unbind status=%d body=%s", rec.Code, rec.Body.String())
	}
	rebindCode, _ := extIssueCode(t, h, "ext-a", 1)
	rebind := extExchange(t, h, rebindCode)
	if rebind.Code != http.StatusOK {
		t.Fatalf("rebind status=%d body=%s", rebind.Code, rebind.Body.String())
	}
	reboundToken, _ := extDecode(t, rebind)["bindingToken"].(string)
	if rec := extRevokeSelf(t, h, reboundToken); rec.Code != http.StatusOK {
		t.Fatalf("self revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Revoke a second unused code through the admin endpoint as well.
	unusedCode, unusedID := extIssueCode(t, h, "ext-a", 1)
	_ = unusedCode
	revoke := httptest.NewRecorder()
	rreq := extRequest(http.MethodPost, "/api/v1/agents/ext-a/join-codes/"+unusedID+"/revoke", "{}")
	rreq.SetPathValue("id", "ext-a")
	rreq.SetPathValue("codeId", unusedID)
	h.RevokeJoinCode(revoke, rreq)
	if revoke.Code != http.StatusOK {
		t.Fatalf("revoke unused code status=%d body=%s", revoke.Code, revoke.Body.String())
	}

	keys, err := sc.ListObjects(context.Background(), "audit/")
	if err != nil || len(keys) == 0 {
		t.Fatalf("audit objects = %v, err=%v", keys, err)
	}
	var all strings.Builder
	for _, name := range keys {
		key := "audit/" + strings.TrimPrefix(name, "audit/")
		data, err := sc.GetObject(context.Background(), key)
		if err != nil {
			t.Fatalf("read audit %s: %v", key, err)
		}
		all.Write(data)
	}
	text := all.String()
	for _, action := range []string{
		"external_agent_exchange",
		"external_agent_revoke",
		"external_agent_unbind",
		"external_agent_join_code_revoke",
	} {
		if !strings.Contains(text, `"action":"`+action+`"`) {
			t.Fatalf("audit missing action %q in %s", action, text)
		}
	}
	for _, secret := range []string{code, bindingToken, reboundToken, "matrix-password-ext-a", "matrix-token-ext-a", unusedCode, codeID} {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("audit leaked secret %q: %s", secret, text)
		}
	}
}

func TestExternalAgentRevokeJoinCodeRejectsInactiveStates(t *testing.T) {
	h, k8s, _, _ := newExternalAgentTestKit(t, nil)
	if rec := extCreateAgent(t, h, "ext-a", "", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, codeID := extIssueCode(t, h, "ext-a", 1)
	if rec := extExchange(t, h, code); rec.Code != http.StatusOK {
		t.Fatalf("exchange status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A consumed code cannot be revoked; report a state conflict.
	rec := httptest.NewRecorder()
	req := extRequest(http.MethodPost, "/api/v1/agents/ext-a/join-codes/"+codeID+"/revoke", "{}")
	req.SetPathValue("id", "ext-a")
	req.SetPathValue("codeId", codeID)
	h.RevokeJoinCode(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("revoke consumed code status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unknown code ID and agent are 404.
	rec = httptest.NewRecorder()
	req = extRequest(http.MethodPost, "/api/v1/agents/ext-a/join-codes/jc-missing/revoke", "{}")
	req.SetPathValue("id", "ext-a")
	req.SetPathValue("codeId", "jc-missing")
	h.RevokeJoinCode(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoke unknown code status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = extRequest(http.MethodPost, "/api/v1/agents/missing/join-codes/"+codeID+"/revoke", "{}")
	req.SetPathValue("id", "missing")
	req.SetPathValue("codeId", codeID)
	h.RevokeJoinCode(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoke missing agent status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A code that expires before revocation is reported gone and marked EXPIRED.
	expiredCode, expiredID := extIssueCode(t, h, "ext-a", 1)
	_ = expiredCode
	h.now = func() time.Time { return extTestNow.Add(2 * time.Hour) }
	rec = httptest.NewRecorder()
	req = extRequest(http.MethodPost, "/api/v1/agents/ext-a/join-codes/"+expiredID+"/revoke", "{}")
	req.SetPathValue("id", "ext-a")
	req.SetPathValue("codeId", expiredID)
	h.RevokeJoinCode(rec, req)
	if rec.Code != http.StatusGone {
		t.Fatalf("revoke expired code status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extAgent(t, k8s, "ext-a"); joinCodeByID(got, expiredID).State != v1beta1.JoinCodeStateExpired {
		t.Fatalf("expired code state = %+v, want EXPIRED", joinCodeByID(got, expiredID))
	}
}

func TestExternalAgentUnbindFallsBackToForceLeave(t *testing.T) {
	team := &v1beta1.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team1", Namespace: "ns"},
		Status:     v1beta1.TeamStatus{TeamRoomID: "!team1:test"},
	}
	h, k8s, mx, _ := newExternalAgentTestKit(t, nil, team)
	if rec := extCreateAgent(t, h, "ext-a", "team1", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, _ := extIssueCode(t, h, "ext-a", 1)
	if rec := extExchange(t, h, code); rec.Code != http.StatusOK {
		t.Fatalf("exchange status=%d body=%s", rec.Code, rec.Body.String())
	}
	mx.mu.Lock()
	mx.onKick = func(roomID, userID string) error { return fmt.Errorf("not a member") }
	mx.mu.Unlock()
	if rec := extUnbind(t, h, "ext-a"); rec.Code != http.StatusOK {
		t.Fatalf("unbind status=%d body=%s", rec.Code, rec.Body.String())
	}
	var forceLeave, rotate bool
	for _, cmd := range mx.commands() {
		if strings.Contains(cmd, "!admin users force-leave-room @ext-a:test !team1:test") {
			forceLeave = true
		}
		if strings.HasPrefix(cmd, "!admin users reset-password @ext-a:test ") {
			rotate = true
		}
	}
	if !forceLeave || !rotate {
		t.Fatalf("admin commands = %v, want force-leave-room and reset-password", mx.commands())
	}
	if got := extAgent(t, k8s, "ext-a"); got.Status.BindingTokenHash != "" || len(got.Status.RoomIDs) != 0 {
		t.Fatalf("agent status after fallback revocation = %+v", got.Status)
	}
}

func TestExternalAgentAppServiceExchange(t *testing.T) {
	scheme := newServerTestScheme(t)
	k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1beta1.Human{
		ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "ns"},
		Spec:       v1beta1.HumanSpec{DisplayName: "Owner", Username: "owner", PermissionLevel: 2},
	}).Build()
	mx := &fakeExternalMatrix{}
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer home.Close()
	h := NewExternalAgentHandler(k8s, "ns", mx, home.URL, true, "admin", nil)
	h.rlLimit = 1000
	h.now = func() time.Time { return extTestNow }
	if rec := extCreateAgent(t, h, "ext-a", "", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, _ := extIssueCode(t, h, "ext-a", 1)
	rec := extExchange(t, h, code)
	if rec.Code != http.StatusOK {
		t.Fatalf("appservice exchange status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(mx.appServiceIDs) != 1 || mx.appServiceIDs[0] != "ext-a" {
		t.Fatalf("appservice ensure calls = %v", mx.appServiceIDs)
	}
	if mx.ensureCount() != 0 {
		t.Fatalf("password path must not run in appservice mode, got %d calls", mx.ensureCount())
	}
	if pwd, _ := extDecode(t, rec)["matrix"].(map[string]any)["password"].(string); pwd != "" {
		t.Fatalf("appservice password = %q, want empty", pwd)
	}
}

func TestExternalAgentJoinRateLimit(t *testing.T) {
	h, _, _, _ := newExternalAgentTestKit(t, nil)
	h.rlLimit = 3
	body, _ := json.Marshal(map[string]string{"code": "JN-does-not-exist"})
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		req := extRequest(http.MethodPost, "/api/v1/join", string(body))
		req.RemoteAddr = "192.0.2.10:1234"
		h.ExchangeJoin(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("attempt %d status=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	req := extRequest(http.MethodPost, "/api/v1/join", string(body))
	req.RemoteAddr = "192.0.2.10:4321"
	h.ExchangeJoin(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited attempt status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Another IP keeps its own bucket.
	rec = httptest.NewRecorder()
	req = extRequest(http.MethodPost, "/api/v1/join", string(body))
	req.RemoteAddr = "192.0.2.11:1234"
	h.ExchangeJoin(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other IP status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestExternalAgentUnbindMatrixRevokesEvenWithoutBinding(t *testing.T) {
	h, k8s, mx, _ := newExternalAgentTestKit(t, nil)
	if rec := extCreateAgent(t, h, "ext-a", "", ""); rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, codeID := extIssueCode(t, h, "ext-a", 1)
	_ = code
	// An agent that never bound has no Matrix account to revoke.
	if rec := extUnbind(t, h, "ext-a"); rec.Code != http.StatusOK {
		t.Fatalf("unbind unbound agent status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(mx.kicks()) != 0 || len(mx.commands()) != 0 {
		t.Fatalf("unbound agent should not touch Matrix: kicks=%v commands=%v", mx.kicks(), mx.commands())
	}
	// Outstanding pre-bind codes are still revoked.
	if got := extAgent(t, k8s, "ext-a"); joinCodeByID(got, codeID).State != v1beta1.JoinCodeStateRevoked {
		t.Fatalf("pre-bind code after unbind = %+v, want REVOKED", joinCodeByID(got, codeID))
	}
	if rec := extUnbind(t, h, "ext-a"); rec.Code != http.StatusOK {
		t.Fatalf("repeat unbind status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := extAgent(t, k8s, "ext-a"); got.Status.Status != v1beta1.ExternalAgentStatusUnbound {
		t.Fatalf("status = %q", got.Status.Status)
	}
}

func joinCodeByID(agent *v1beta1.ExternalAgent, codeID string) *v1beta1.JoinCode {
	for i := range agent.Spec.JoinCodes {
		if agent.Spec.JoinCodes[i].CodeID == codeID {
			return &agent.Spec.JoinCodes[i]
		}
	}
	return &v1beta1.JoinCode{}
}
