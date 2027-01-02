// Package credentialapproval gates Worker credential use independently of
// native command autonomy. Only a verified human can settle a pending call.
package credentialapproval

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/grants"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/secureenv"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/pkg/envproxy"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const API = "/api/v1/credential-approvals"

type Source interface {
	EnvAuthority(context.Context, string) (envproxy.Authority, error)
}

type Handler struct {
	store   grants.Store
	client  client.Reader
	ns      string
	source  Source
	mu      sync.Mutex
	queue   []*ticket
	seen    map[string]int64
	timeout time.Duration
}
type view struct {
	ID      string `json:"id"`
	Worker  string `json:"worker"`
	Field   string `json:"field"`
	Host    string `json:"host"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	Expires int64  `json:"expiresAt"`
}

type ticket struct {
	view
	check  envproxy.Check
	ctx    context.Context
	key    string
	answer chan bool
}

func New(c client.Reader, ns string, s Source, store grants.Store) *Handler {
	return &Handler{client: c, store: store, ns: ns, source: s, seen: map[string]int64{}, timeout: envproxy.DecisionTimeout}
}

type rules struct {
	subject  grants.Ref
	snapshot grants.Snapshot
	hosts    map[string][]string
}

func (g rules) versionID(s *corev1.Secret) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(g.subject.ID+"/"+s.Name+"/"+g.snapshot.Version)))
}

func (h *Handler) load(ctx context.Context, worker string) (*corev1.Secret, *rules, error) {
	var w v1.Worker
	if h.client.Get(ctx, client.ObjectKey{Namespace: h.ns, Name: worker}, &w) != nil || !w.DeletionTimestamp.IsZero() || w.Spec.SecureEnvRevision == "" {
		return nil, nil, errors.New("no credentials")
	}
	s, err := secureenv.Read(ctx, h.client, h.ns, worker, w.UID, w.Spec.SecureEnvRevision)
	if err != nil {
		return nil, nil, err
	}
	sub := grants.Worker(string(w.UID))
	snap, err := h.store.List(ctx, sub)
	if err != nil {
		return nil, nil, err
	}
	g := &rules{subject: sub, snapshot: snap, hosts: map[string][]string{}}
	for _, grant := range snap.Grants {
		if grant.Relation == grants.CredentialSend(sub, grant.Resource.ID, grant.Target.ID) && len(s.Data[grant.Resource.ID]) != 0 {
			field := grant.Resource.ID
			g.hosts[field] = append(g.hosts[field], grant.Target.ID)
		}
	}
	return s, g, nil
}

func (h *Handler) verify(ctx context.Context, c envproxy.Check) (*corev1.Secret, *rules, error) {
	s, g, err := h.load(ctx, c.Worker)
	if err != nil || s.Name != secureenv.Name(c.Revision) || string(metav1.GetControllerOf(s).UID) != c.UID || len(s.Data[c.Field]) == 0 {
		return nil, nil, errors.New("credential changed")
	}
	return s, g, nil
}

func (h *Handler) Check(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var c envproxy.Check
	deny := func() { http.Error(w, "denied", 403) }
	now := time.Now().Unix()
	if err != nil || json.Unmarshal(body, &c) != nil || len(c.Nonce) < 20 || c.Timestamp < now-15 || c.Timestamp > now+15 || !envproxy.ValidHost(c.Host) || !secureenv.Allowed(c.Field) || len(validation.IsDNS1123Subdomain(c.Worker)) != 0 || len(r.Header.Get("X-Envproxy-Check")) != 64 {
		deny()
		return
	}
	a, err := h.source.EnvAuthority(r.Context(), c.Worker)
	if err != nil || a.Identity != c.Identity || len(a.Key) < 32 || !hmac.Equal([]byte(r.Header.Get("X-Envproxy-Check")), []byte(envproxy.MAC(a.Key, "check", body))) {
		deny()
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()
	h.mu.Lock()
	for nonce, until := range h.seen {
		if now > until {
			delete(h.seen, nonce)
		}
	}
	if _, ok := h.seen[c.Nonce]; ok || len(h.seen) >= 16384 {
		h.mu.Unlock()
		deny()
		return
	}
	h.seen[c.Nonce] = c.Timestamp + 15
	_, g, err := h.verify(ctx, c)
	if err != nil {
		h.mu.Unlock()
		deny()
		return
	}
	allowed := g.snapshot.Allows(grants.CredentialSend(g.subject, c.Field, c.Host))
	if !allowed {
		if len(h.queue) >= 64 {
			h.mu.Unlock()
			deny()
			return
		}
		deadline, _ := ctx.Deadline()
		t := &ticket{
			view:  view{ID: rand.Text(), Worker: c.Worker, Field: c.Field, Host: c.Host, Method: c.Method, Path: c.Path, Expires: deadline.UnixMilli()},
			check: c, key: a.Key, ctx: ctx, answer: make(chan bool, 1),
		}
		h.queue = append(h.queue, t)
		h.mu.Unlock()
		select {
		case allowed = <-t.answer:
		case <-ctx.Done():
		}
		h.mu.Lock()
		h.remove(t)
	}
	h.mu.Unlock()
	if !allowed || ctx.Err() != nil {
		deny()
		return
	}
	io.WriteString(w, envproxy.MAC(a.Key, "allow", body))
}

func (h *Handler) remove(t *ticket) {
	if i := slices.Index(h.queue, t); i >= 0 {
		h.queue = slices.Delete(h.queue, i, i+1)
	}
}

type action struct {
	ID       string `json:"id"`
	Decision string `json:"decision"`
	Worker   string `json:"worker"`
	Field    string `json:"field"`
	Host     string `json:"host"`
	Version  string `json:"version"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u := auth.CallerFromContext(r.Context())
	if u == nil || u.Role != auth.RoleAdmin || u.MatrixUserID == "" {
		http.Error(w, "verified human admin required", 403)
		return
	}
	var op action
	if r.Method == http.MethodPost {
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&op) != nil {
			http.Error(w, "invalid decision", 400)
			return
		}
	} else if r.Method != http.MethodGet {
		http.Error(w, "unsupported", 405)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	ctx := r.Context()
	if r.Method == http.MethodGet {
		if name := r.URL.Query().Get("worker"); name != "" {
			s, g, err := h.load(ctx, name)
			if err != nil {
				http.Error(w, "unavailable", 404)
				return
			}
			httputil.WriteJSON(w, 200, map[string]any{"version": g.versionID(s), "hosts": g.hosts})
			return
		}
		pending := []view{}
		for _, t := range h.queue {
			if t.ctx.Err() == nil {
				pending = append(pending, t.view)
			}
		}
		httputil.WriteJSON(w, 200, pending)
		return
	}
	if op.Decision == "add" || op.Decision == "remove" {
		s, g, err := h.load(ctx, op.Worker)
		if err != nil || op.Version == "" || op.Version != g.versionID(s) || len(s.Data[op.Field]) == 0 || !envproxy.ValidHost(op.Host) || strings.HasSuffix(strings.ToUpper(op.Field), "_BASE_URL") {
			http.Error(w, "invalid or stale policy", 409)
			return
		}
		if !h.update(ctx, u.MatrixUserID, g, op.Field, op.Host, op.Decision == "add") {
			http.Error(w, "policy conflict", 409)
			return
		}
		httputil.WriteJSON(w, 200, map[string]string{"status": "saved"})
		return
	}
	for _, t := range h.queue {
		if op.ID != t.ID || t.ctx.Err() != nil {
			continue
		}
		if op.Decision != "once" && op.Decision != "always" && op.Decision != "deny" {
			http.Error(w, "invalid decision", 400)
			return
		}
		if op.Decision != "deny" {
			a, err := h.source.EnvAuthority(ctx, t.Worker)
			if err != nil || a.Identity != t.check.Identity || a.Key != t.key {
				http.Error(w, "worker changed", 409)
				return
			}
			_, g, err := h.verify(ctx, t.check)
			if err != nil || t.ctx.Err() != nil || (op.Decision == "always" && !h.update(t.ctx, u.MatrixUserID, g, t.Field, t.Host, true)) {
				http.Error(w, "expired or changed", 409)
				return
			}
		}
		h.remove(t)
		t.answer <- op.Decision != "deny"
		httputil.WriteJSON(w, 200, map[string]string{"id": t.ID, "status": op.Decision})
		return
	}
	http.Error(w, "no longer pending", 410)
}

func (h *Handler) update(ctx context.Context, actor string, g *rules, field, host string, add bool) bool {
	if add && len(g.hosts[field]) >= 128 {
		return false
	}
	return h.store.Set(ctx, grants.CredentialSend(g.subject, field, host), actor, g.snapshot.Version, add) == nil
}
