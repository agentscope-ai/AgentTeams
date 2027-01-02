package credentialapproval

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/grants"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/secureenv"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/pkg/envproxy"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"strings"
	"testing"
	"time"
)

type authority struct{ envproxy.Authority }

func (a authority) EnvAuthority(context.Context, string) (envproxy.Authority, error) {
	return a.Authority, nil
}

func TestCredentialLifecycle(t *testing.T) {
	dir := t.TempDir()
	scheme := runtime.NewScheme()
	if v1.AddToScheme(scheme) != nil || corev1.AddToScheme(scheme) != nil {
		t.Fatal("scheme")
	}
	w := &v1.Worker{}
	w.Name = "example"
	w.UID = "one"
	w.Spec.SecureEnvRevision = strings.Repeat("a", 32)
	secret := secureenv.New(w, w.Spec.SecureEnvRevision, map[string][]byte{"K": []byte("keep-private"), "OTHER": []byte("sensitive")})
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w, secret).Build()
	a := authority{envproxy.Authority{Identity: envproxy.Identity{Worker: w.Name, UID: "one", Revision: w.Spec.SecureEnvRevision}, Key: rand.Text() + rand.Text()}}
	h := New(client, "", a, grants.NewFile(dir))
	admin := &auth.CallerIdentity{Role: auth.RoleAdmin, MatrixUserID: "@admin:test"}
	call := func(user *auth.CallerIdentity, op any, query string) *httptest.ResponseRecorder {
		method := "GET"
		if op != nil {
			method = "POST"
		}
		body, _ := json.Marshal(op)
		req := httptest.NewRequest(method, API+query, bytes.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.CallerKeyForTest(), user)))
		return rec
	}
	check := func(ctx context.Context, c envproxy.Check, key string) <-chan int {
		body, _ := json.Marshal(c)
		req := httptest.NewRequestWithContext(ctx, "POST", envproxy.CheckPath, bytes.NewReader(body))
		req.Header.Set("X-Envproxy-Check", envproxy.MAC(key, "check", body))
		rec := httptest.NewRecorder()
		result := make(chan int, 1)
		go func() {
			h.Check(rec, req)
			if rec.Code == 200 && rec.Body.String() != envproxy.MAC(a.Key, "allow", body) {
				result <- 0
				return
			}
			result <- rec.Code
		}()
		return result
	}
	get := func() view {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var list []view
			if json.Unmarshal(call(admin, nil, "").Body.Bytes(), &list) == nil && len(list) > 0 {
				return list[0]
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("missing ticket")
		return view{}
	}
	ctx := context.Background()
	probe := func() envproxy.Check {
		return envproxy.Check{Identity: a.Identity, Field: "K", Host: "service.example", Method: "POST", Path: "/action", Nonce: rand.Text(), Timestamp: time.Now().Unix()}
	}
	c := probe()
	if <-check(ctx, c, "wrong") != 403 {
		t.Fatal("accepted forgery")
	}
	pending := check(ctx, c, a.Key)
	ticket := get()
	if ticket.Host != c.Host || ticket.Path != c.Path || ticket.Field != "K" {
		t.Fatal("bad display")
	}
	if <-check(ctx, c, a.Key) != 403 {
		t.Fatal("replay")
	}
	decide := action{ID: ticket.ID, Decision: "once"}
	for _, actor := range []*auth.CallerIdentity{{Role: auth.RoleManager}, {Role: auth.RoleWorker}, {Role: auth.RoleAdmin}, {Role: auth.RoleHuman, MatrixUserID: "@viewer:test"}} {
		if call(actor, decide, "").Code != 403 {
			t.Fatal("wrong caller")
		}
	}
	if call(admin, decide, "").Code != 200 || <-pending != 200 || call(admin, decide, "").Code != 410 {
		t.Fatal("one-shot failed")
	}
	path := filepath.Join(dir, "authorization", "grants.json")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("one-shot persisted")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	pending = check(cancelCtx, probe(), a.Key)
	ticket = get()
	cancel()
	if <-pending != 403 || call(admin, action{ID: ticket.ID, Decision: "always"}, "").Code != 410 {
		t.Fatal("late decision applied")
	}
	pending = check(ctx, probe(), a.Key)
	if call(admin, action{ID: get().ID, Decision: "always"}, "").Code != 200 || <-pending != 200 {
		t.Fatal("always")
	}
	bytesOnDisk, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(bytesOnDisk), "keep-private") || strings.Contains(string(bytesOnDisk), a.Key) {
		t.Fatal("invalid policy file")
	}
	h = New(client, "", a, grants.NewFile(dir))
	h.timeout = 100 * time.Millisecond
	if <-check(ctx, probe(), a.Key) != 200 {
		t.Fatal("grant lost on restart")
	}
	changed := probe()
	changed.Field = "OTHER"
	if <-check(ctx, changed, a.Key) != 403 {
		t.Fatal("field mismatch or timeout")
	}
	changed = probe()
	changed.Host = "sub.service.example"
	if <-check(ctx, changed, a.Key) != 403 {
		t.Fatal("subdomain matched")
	}
	var state action
	if err := json.Unmarshal(call(admin, nil, "?worker=example").Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	state.Worker = w.Name
	state.Decision = "remove"
	state.Field = "K"
	state.Host = c.Host
	if call(admin, state, "").Code != 200 || call(admin, state, "").Code != 409 || <-check(ctx, probe(), a.Key) != 403 {
		t.Fatal("revocation or stale write")
	}
	state.Decision = "add"
	json.Unmarshal(call(admin, nil, "?worker=example").Body.Bytes(), &state)
	if call(admin, state, "").Code != 200 || <-check(ctx, probe(), a.Key) != 200 {
		t.Fatal("manual grant")
	}
	w.Spec.SecureEnvRevision = strings.Repeat("c", 32)
	if err := client.Update(ctx, w); err != nil {
		t.Fatal(err)
	}
	if <-check(ctx, probe(), a.Key) != 403 {
		t.Fatal("stale secret")
	}
}
