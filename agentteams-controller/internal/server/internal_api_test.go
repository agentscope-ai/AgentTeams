package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
)

type internalStaticAuth struct {
	id    *authpkg.CallerIdentity
	token string
	err   error
}

func (a *internalStaticAuth) Authenticate(ctx context.Context, token string) (*authpkg.CallerIdentity, error) {
	if a.err != nil {
		return nil, a.err
	}
	if token != a.token {
		return nil, errors.New("invalid token")
	}
	return a.id, nil
}

func internalTestServer(t *testing.T, objs ...client.Object) (*HTTPServer, client.Client) {
	t.Helper()
	scheme := newProjectTestScheme(t)
	builder := fake.NewClientBuilder().WithScheme(scheme)
	if len(objs) > 0 {
		builder = builder.WithObjects(objs...)
	}
	k8s := builder.Build()
	mw := authpkg.NewMiddleware(&internalStaticAuth{
		token: "public-token",
		id: &authpkg.CallerIdentity{
			MatrixUserID:         "@admin:matrix.local",
			HumanPermissionLevel: 1,
			Role:                 authpkg.RoleAdmin,
			Username:             "admin",
			Teams:                []string{"team-a"},
			Capabilities:         []string{"external_sources"},
			AccessibleWorkers:    []string{"w1"},
		},
	}, nil, authpkg.NewAuthorizer(), k8s, "default")
	srv := NewHTTPServer(":0", ServerDeps{
		Client:               k8s,
		Namespace:            "default",
		KubeMode:             "embedded",
		ContainerPrefix:      "agentteams-worker-",
		AuthMw:               mw,
		InternalToken:        "internal-token",
		ControllerName:       "ctl-a",
		DefaultWorkerRuntime: "qwenpaw",
		DefaultModel:         "m-default",
	})
	return srv, k8s
}

func internalRequest(t *testing.T, srv *HTTPServer, method, path, body, token, timestamp, requestID string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if timestamp == "" {
		timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	r.Header.Set("X-AT-Timestamp", timestamp)
	if requestID == "" {
		requestID = "req-1"
	}
	if requestID != "-" { // "-" keeps the header absent on purpose
		r.Header.Set("X-AT-Request-Id", requestID)
	}
	rec := httptest.NewRecorder()
	srv.Mux.ServeHTTP(rec, r)
	return rec
}

func TestInternalGuard(t *testing.T) {
	srv, _ := internalTestServer(t)
	cases := []struct {
		name      string
		token     string
		timestamp string
		requestID string
		want      int
	}{
		{"missing token", "", "", "", http.StatusUnauthorized},
		{"wrong token", "nope", "", "", http.StatusUnauthorized},
		{"missing timestamp", "internal-token", "not-a-time", "", http.StatusUnauthorized},
		{"stale timestamp", "internal-token", time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339), "", http.StatusUnauthorized},
		{"missing request id", "internal-token", "", "-", http.StatusBadRequest},
		{"ok", "internal-token", "", "", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/token-review",
				`{"token":"public-token"}`, tc.token, tc.timestamp, tc.requestID)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestInternalTokenReview(t *testing.T) {
	srv, _ := internalTestServer(t)
	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/token-review", `{"token":"public-token"}`, "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	var id internalIdentity
	if err := json.Unmarshal(rec.Body.Bytes(), &id); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if id.Role != authpkg.RoleAdmin || id.Username != "admin" || id.MatrixUserID == "" || len(id.Teams) != 1 {
		t.Fatalf("identity = %+v", id)
	}

	bad := internalRequest(t, srv, http.MethodPost, "/internal/v1/token-review", `{"token":"wrong"}`, "internal-token", "", "")
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("invalid token status = %d", bad.Code)
	}
	empty := internalRequest(t, srv, http.MethodPost, "/internal/v1/token-review", `{}`, "internal-token", "", "")
	if empty.Code != http.StatusBadRequest {
		t.Fatalf("empty token status = %d", empty.Code)
	}
}

const wireSpecJSON = `{"workerName":"Worker One","model":"m1","modelProvider":"apig","runtime":"qwenpaw","containerManaged":true,"state":"Running","env":{"A":"b"},"soul":"s","skills":["s1"]}`

func TestInternalProvisionCreatesAndOrders(t *testing.T) {
	srv, k8s := internalTestServer(t)
	body := func(gen int64, model string) string {
		return `{"name":"w1","generation":` + strconv.FormatInt(gen, 10) + `,"spec":` + strings.Replace(wireSpecJSON, `"m1"`, `"`+model+`"`, 1) + `}`
	}

	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/workers/w1/provision", body(1, "m1"), "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("provision create = %d %s", rec.Code, rec.Body.String())
	}
	var w v1beta1.Worker
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w1"}, &w); err != nil {
		t.Fatalf("get created worker: %v", err)
	}
	if w.Spec.Model != "m1" || w.Spec.Runtime != "qwenpaw" || w.Spec.WorkerName != "Worker One" {
		t.Fatalf("spec = %+v", w.Spec)
	}
	if w.Spec.ContainerManaged == nil || !*w.Spec.ContainerManaged || w.Spec.State == nil || *w.Spec.State != "Running" {
		t.Fatalf("containerManaged/state = %+v", w.Spec)
	}
	if w.Annotations[provisionGenerationAnnotation] != "1" {
		t.Fatalf("generation annotation = %q", w.Annotations[provisionGenerationAnnotation])
	}
	if w.Labels[v1beta1.LabelController] != "ctl-a" {
		t.Fatalf("controller label = %q", w.Labels[v1beta1.LabelController])
	}
	if _, ok := w.Annotations[modelGrantAnnotation]; !ok {
		t.Fatalf("implicit model grant annotation missing: %v", w.Annotations)
	}

	// Same generation redelivery (even with a different model) is a no-op.
	rec = internalRequest(t, srv, http.MethodPost, "/internal/v1/workers/w1/provision", body(1, "m2"), "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("redelivery = %d", rec.Code)
	}
	_ = k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w1"}, &w)
	if w.Spec.Model != "m1" {
		t.Fatalf("redelivery overwrote spec: model = %q", w.Spec.Model)
	}

	// Older generation after a newer one never applies.
	rec = internalRequest(t, srv, http.MethodPost, "/internal/v1/workers/w1/provision", body(3, "m3"), "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("gen3 = %d", rec.Code)
	}
	rec = internalRequest(t, srv, http.MethodPost, "/internal/v1/workers/w1/provision", body(2, "m2"), "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("gen2 after gen3 = %d", rec.Code)
	}
	_ = k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w1"}, &w)
	if w.Spec.Model != "m3" || w.Annotations[provisionGenerationAnnotation] != "3" {
		t.Fatalf("out-of-order provision applied: model=%q gen=%q", w.Spec.Model, w.Annotations[provisionGenerationAnnotation])
	}
}

func TestInternalProvisionDefaultsAndValidation(t *testing.T) {
	srv, k8s := internalTestServer(t)
	// Empty spec: runtime and model defaults, containerManaged true.
	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/workers/w2/provision", `{"name":"w2","generation":1,"spec":{}}`, "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("defaults = %d %s", rec.Code, rec.Body.String())
	}
	var w v1beta1.Worker
	_ = k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w2"}, &w)
	if w.Spec.Runtime != "qwenpaw" || w.Spec.Model != "m-default" || w.Spec.ContainerManaged == nil || !*w.Spec.ContainerManaged {
		t.Fatalf("defaults not applied: %+v", w.Spec)
	}

	bad := []struct {
		name string
		body string
	}{
		{"zero generation", `{"name":"w3","generation":0,"spec":{}}`},
		{"name mismatch", `{"name":"other","generation":1,"spec":{}}`},
		{"bad spec", `{"name":"w3","generation":1,"spec":{"skills":"not-an-array"}}`},
		{"copaw", `{"name":"w3","generation":1,"spec":{"runtime":"copaw"}}`},
	}
	for _, tc := range bad {
		rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/workers/w3/provision", tc.body, "internal-token", "", "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
}

func TestInternalDeprovisionAndExecution(t *testing.T) {
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "w4",
			Namespace:   "default",
			Annotations: map[string]string{provisionGenerationAnnotation: "7"},
		},
		Spec: v1beta1.WorkerSpec{Model: "m", Runtime: "qwenpaw"},
		Status: v1beta1.WorkerStatus{
			Phase:            "Running",
			ContainerState:   "running",
			MatrixUserID:     "@w4:matrix.local",
			RoomID:           "!r:matrix.local",
			AgentStatus:      "idle",
			RunningTaskCount: intPtr(0),
			LastRunAt:        "2026-11-13T00:00:00Z",
		},
	}
	srv, k8s := internalTestServer(t, worker)

	rec := internalRequest(t, srv, http.MethodGet, "/internal/v1/workers/w4/execution", "", "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("execution = %d %s", rec.Code, rec.Body.String())
	}
	var got executionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode execution: %v", err)
	}
	if got.Name != "w4" || got.Generation != 7 || got.Phase != "Running" || got.MatrixUserID == "" || got.RunningTaskCount == nil {
		t.Fatalf("execution = %+v", got)
	}

	missing := internalRequest(t, srv, http.MethodGet, "/internal/v1/workers/nope/execution", "", "internal-token", "", "")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing execution = %d", missing.Code)
	}

	del := internalRequest(t, srv, http.MethodPost, "/internal/v1/workers/w4/deprovision", `{"name":"w4","generation":7}`, "internal-token", "", "")
	if del.Code != http.StatusOK {
		t.Fatalf("deprovision = %d %s", del.Code, del.Body.String())
	}
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w4"}, &v1beta1.Worker{}); err == nil {
		t.Fatalf("worker still exists after deprovision")
	}
	again := internalRequest(t, srv, http.MethodPost, "/internal/v1/workers/w4/deprovision", `{"name":"w4","generation":7}`, "internal-token", "", "")
	if again.Code != http.StatusOK {
		t.Fatalf("idempotent deprovision = %d", again.Code)
	}
}

// TestInternalProvisionIncarnation pins delete→create: the same generation in
// a new life must apply (the old annotation cannot block it), and a sync
// event (no spec) must not touch the stored spec.
func TestInternalProvisionIncarnation(t *testing.T) {
	srv, k8s := internalTestServer(t)
	body := func(gen int64, inc, model string, withSpec bool) string {
		spec := ""
		if withSpec {
			spec = `,"spec":{"model":"` + model + `","runtime":"qwenpaw"}`
		}
		return `{"name":"w-inc","generation":` + strconv.FormatInt(gen, 10) +
			`,"incarnation":"` + inc + `"` + spec + `}`
	}
	post := func(body string, path string) int {
		return internalRequest(t, srv, http.MethodPost, path, body, "internal-token", "", "").Code
	}

	if got := post(body(1, "life-A", "m1", true), "/internal/v1/workers/w-inc/provision"); got != http.StatusOK {
		t.Fatalf("create = %d", got)
	}
	// New life, same generation, different incarnation: must apply.
	if got := post(body(1, "life-B", "m2", true), "/internal/v1/workers/w-inc/provision"); got != http.StatusOK {
		t.Fatalf("recreate = %d", got)
	}
	var w v1beta1.Worker
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w-inc"}, &w); err != nil {
		t.Fatalf("get: %v", err)
	}
	if w.Spec.Model != "m2" || w.Annotations[provisionIncarnationAnnotation] != "life-B" {
		t.Fatalf("new life not applied: model=%q inc=%q", w.Spec.Model, w.Annotations[provisionIncarnationAnnotation])
	}

	// Generation-only sync: annotations move, spec stays.
	if got := post(body(2, "life-B", "", false), "/internal/v1/workers/w-inc/provision"); got != http.StatusOK {
		t.Fatalf("sync = %d", got)
	}
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w-inc"}, &w); err != nil {
		t.Fatalf("get after sync: %v", err)
	}
	if w.Spec.Model != "m2" || w.Annotations[provisionGenerationAnnotation] != "2" {
		t.Fatalf("sync changed the spec or generation: model=%q gen=%q", w.Spec.Model, w.Annotations[provisionGenerationAnnotation])
	}
}

// TestInternalDeprovisionStaleIncarnation: a delayed deprovision from a
// previous life must not delete the current CR.
func TestInternalDeprovisionStaleIncarnation(t *testing.T) {
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "w-stale",
			Namespace: "default",
			Annotations: map[string]string{
				provisionGenerationAnnotation:  "1",
				provisionIncarnationAnnotation: "life-B",
			},
		},
	}
	srv, k8s := internalTestServer(t, worker)
	path := "/internal/v1/workers/w-stale/deprovision"

	// Stale life: no-op, worker survives.
	rec := internalRequest(t, srv, http.MethodPost, path, `{"name":"w-stale","generation":1,"incarnation":"life-A"}`, "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("stale deprovision = %d", rec.Code)
	}
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w-stale"}, &v1beta1.Worker{}); err != nil {
		t.Fatalf("stale deprovision deleted the current CR: %v", err)
	}

	// Current life: deletes.
	rec = internalRequest(t, srv, http.MethodPost, path, `{"name":"w-stale","generation":1,"incarnation":"life-B"}`, "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("current deprovision = %d", rec.Code)
	}
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w-stale"}, &v1beta1.Worker{}); err == nil {
		t.Fatalf("current deprovision did not delete the CR")
	}
}

func TestInternalManagerProvision(t *testing.T) {
	srv, k8s := internalTestServer(t)
	body := func(gen int64, model string) string {
		return `{"name":"default","generation":` + strconv.FormatInt(gen, 10) + `,"incarnation":"mgr-1","spec":{"model":"` + model + `","runtime":"qwenpaw"}}`
	}
	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/managers/default/provision", body(1, "m1"), "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("manager provision create = %d %s", rec.Code, rec.Body.String())
	}
	var manager v1beta1.Manager
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: "default", Namespace: "default"}, &manager); err != nil {
		t.Fatalf("get created manager: %v", err)
	}
	if manager.Spec.Model != "m1" || appliedProvision(manager.Annotations).generation != 1 {
		t.Fatalf("manager = %+v annotations=%v", manager.Spec, manager.Annotations)
	}
	rec = internalRequest(t, srv, http.MethodPost, "/internal/v1/managers/default/provision", body(2, "m2"), "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("manager provision update = %d %s", rec.Code, rec.Body.String())
	}
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: "default", Namespace: "default"}, &manager); err != nil {
		t.Fatalf("get updated manager: %v", err)
	}
	if manager.Spec.Model != "m2" || appliedProvision(manager.Annotations).generation != 2 {
		t.Fatalf("manager after update = %+v annotations=%v", manager.Spec, manager.Annotations)
	}
	// A stale redelivery must not overwrite a newer generation.
	rec = internalRequest(t, srv, http.MethodPost, "/internal/v1/managers/default/provision", body(1, "stale"), "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("manager stale provision = %d %s", rec.Code, rec.Body.String())
	}
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: "default", Namespace: "default"}, &manager); err != nil {
		t.Fatalf("get manager after stale: %v", err)
	}
	if manager.Spec.Model != "m2" {
		t.Fatalf("stale manager provision overwrote model: %q", manager.Spec.Model)
	}
}

func TestInternalManagerDeprovisionIsIdempotent(t *testing.T) {
	srv, k8s := internalTestServer(t, &v1beta1.Manager{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"},
		Spec:       v1beta1.ManagerSpec{Model: "m-default"},
	})
	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/managers/default/deprovision",
		`{"name":"default","generation":9,"incarnation":"m1"}`, "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("manager deprovision = %d %s", rec.Code, rec.Body.String())
	}
	var mgr v1beta1.Manager
	if err := k8s.Get(context.Background(), client.ObjectKey{Name: "default", Namespace: "default"}, &mgr); err == nil {
		t.Fatal("manager still exists after deprovision")
	}
	again := internalRequest(t, srv, http.MethodPost, "/internal/v1/managers/default/deprovision",
		`{"name":"default","generation":9,"incarnation":"m1"}`, "internal-token", "", "")
	if again.Code != http.StatusOK {
		t.Fatalf("idempotent manager deprovision = %d %s", again.Code, again.Body.String())
	}
}

func TestInternalRoutesDisabledWithoutToken(t *testing.T) {
	scheme := newProjectTestScheme(t)
	k8s := fake.NewClientBuilder().WithScheme(scheme).Build()
	srv := NewHTTPServer(":0", ServerDeps{Client: k8s, Namespace: "default", AuthMw: authpkg.NewMiddleware(nil, nil, authpkg.NewAuthorizer(), k8s, "default")})
	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/token-review", `{"token":"x"}`, "internal-token", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled internal surface = %d, want 404", rec.Code)
	}
}

func intPtr(v int) *int { return &v }
func TestInternalResourceExport(t *testing.T) {
	objs := []client.Object{
		&v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "w-export", Namespace: "default"}, Spec: v1beta1.WorkerSpec{Model: "m1"}},
		&v1beta1.Team{ObjectMeta: metav1.ObjectMeta{Name: "team-export", Namespace: "default"}},
		&v1beta1.Human{ObjectMeta: metav1.ObjectMeta{Name: "human-export", Namespace: "default"}},
		&v1beta1.Manager{ObjectMeta: metav1.ObjectMeta{Name: "manager-export", Namespace: "default"}},
	}
	srv, _ := internalTestServer(t, objs...)
	rec := internalRequest(t, srv, http.MethodGet, "/internal/v1/resources/export", "", "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		ExportedAt string         `json:"exportedAt"`
		Namespace  string         `json:"namespace"`
		Counts     map[string]int `json:"counts"`
		Workers    struct {
			Items []json.RawMessage `json:"items"`
		} `json:"workers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode export: %v", err)
	}
	if got.ExportedAt == "" || got.Namespace != "default" || got.Counts["workers"] != 1 ||
		got.Counts["teams"] != 1 || got.Counts["humans"] != 1 || got.Counts["managers"] != 1 ||
		len(got.Workers.Items) != 1 {
		t.Fatalf("export body = %s", rec.Body.String())
	}
}
func TestInternalHumanProvisionAndDeprovision(t *testing.T) {
	srv, k8s := internalTestServer(t)
	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/humans/alice/provision",
		`{"name":"alice","generation":1,"incarnation":"h1","spec":{"displayName":"Alice","permissionLevel":2}}`,
		"internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("provision = %d: %s", rec.Code, rec.Body.String())
	}
	var human v1beta1.Human
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "alice"}, &human); err != nil {
		t.Fatalf("get human: %v", err)
	}
	if human.Spec.DisplayName != "Alice" || human.Annotations[provisionGenerationAnnotation] != "1" {
		t.Fatalf("provisioned human = %+v", human)
	}
	rec = internalRequest(t, srv, http.MethodPost, "/internal/v1/humans/alice/deprovision",
		`{"name":"alice","generation":2,"incarnation":"h1"}`, "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("deprovision = %d: %s", rec.Code, rec.Body.String())
	}
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "alice"}, &human); !apierrors.IsNotFound(err) {
		t.Fatalf("human after deprovision err = %v", err)
	}
}
func TestInternalTeamProvisionAndDeprovision(t *testing.T) {
	srv, k8s := internalTestServer(t)
	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/teams/team-a/provision",
		`{"name":"team-a","generation":1,"incarnation":"01ARZ3NDEKTSV4RRFFQ69G5FAV","spec":{"teamName":"Team A","workerMembers":[{"name":"w1","role":"team_leader"}]}}`,
		"internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("provision = %d: %s", rec.Code, rec.Body.String())
	}
	var team v1beta1.Team
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "team-a"}, &team); err != nil {
		t.Fatalf("get team: %v", err)
	}
	if team.Spec.TeamName != "Team A" || team.Annotations["agentteams.io/team-id"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Fatalf("provisioned team = %+v", team)
	}
	rec = internalRequest(t, srv, http.MethodPost, "/internal/v1/teams/team-a/deprovision",
		`{"name":"team-a","generation":2,"incarnation":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}`, "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("deprovision = %d: %s", rec.Code, rec.Body.String())
	}
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "team-a"}, &team); !apierrors.IsNotFound(err) {
		t.Fatalf("team after deprovision err = %v", err)
	}
}
func TestInternalWorkerPatchPreservesCRFields(t *testing.T) {
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "w-patch", Namespace: "default"},
		Spec: v1beta1.WorkerSpec{
			Model: "m1", Runtime: "qwenpaw", Soul: "keep-soul",
			AccessEntries: []v1beta1.AccessEntry{{Service: "oss", Permissions: []string{"read"}}},
		},
	}
	srv, k8s := internalTestServer(t, worker)
	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/workers/w-patch/patch",
		`{"name":"w-patch","generation":5,"incarnation":"life-1","patch":{"model":"m2","approvalMode":"allow"}}`,
		"internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("patch = %d: %s", rec.Code, rec.Body.String())
	}
	var got v1beta1.Worker
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "w-patch"}, &got); err != nil {
		t.Fatalf("get worker: %v", err)
	}
	if got.Spec.Model != "m2" || got.Spec.ApprovalMode != "allow" || got.Spec.Soul != "keep-soul" || len(got.Spec.AccessEntries) != 1 {
		t.Fatalf("patched worker = %+v", got.Spec)
	}
	if got.Annotations[provisionGenerationAnnotation] != "5" {
		t.Fatalf("annotations = %v", got.Annotations)
	}
}
func TestInternalWorkerPromptSource(t *testing.T) {
	worker := &v1beta1.Worker{
		ObjectMeta: metav1.ObjectMeta{Name: "w-prompt", Namespace: "default", Annotations: map[string]string{v1beta1.AnnotationPromptSource: v1beta1.PromptSourceWorkspace}},
		Spec:       v1beta1.WorkerSpec{Model: "m1"},
	}
	srv, _ := internalTestServer(t, worker)
	rec := internalRequest(t, srv, http.MethodGet, "/internal/v1/workers/w-prompt/prompt-source", "", "internal-token", "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), v1beta1.PromptSourceWorkspace) {
		t.Fatalf("prompt-source = %d: %s", rec.Code, rec.Body.String())
	}
}
func TestInternalModelAccessTableProvision(t *testing.T) {
	srv, k8s := internalTestServer(t)
	rec := internalRequest(t, srv, http.MethodPost, "/internal/v1/model-access-tables/shared/provision",
		`{"name":"shared","generation":1,"incarnation":"01ARZ3NDEKTSV4RRFFQ69G5FAV","spec":{"main":{"entries":[{"provider":"p","model":"m"}]}}}`,
		"internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("provision = %d: %s", rec.Code, rec.Body.String())
	}
	var table v1beta1.ModelAccessTable
	if err := k8s.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "shared"}, &table); err != nil {
		t.Fatalf("get table: %v", err)
	}
	if table.Spec.Main == nil || table.Annotations["agentteams.io/table-id"] != "01ARZ3NDEKTSV4RRFFQ69G5FAV" {
		t.Fatalf("table = %+v", table)
	}
	rec = internalRequest(t, srv, http.MethodPost, "/internal/v1/model-access-tables/shared/deprovision",
		`{"name":"shared","generation":2,"incarnation":"01ARZ3NDEKTSV4RRFFQ69G5FAV"}`, "internal-token", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("deprovision = %d: %s", rec.Code, rec.Body.String())
	}
}
