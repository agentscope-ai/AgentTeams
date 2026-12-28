package auth

// ExternalAgent persistence seam.
//
// The controller's ExternalAgent surface used to read and write ExternalAgent
// CRs directly. R3 moves that authority into agentteams-service
// (res.external_agents) while keeping the public /api/v1/agents contract and
// the Matrix registration/room operations in the controller.
//
// Two implementations satisfy the same interface:
//
//   - CRExternalAgentStore: the legacy CRD path (default, and the rollback
//     path). Reads use the (possibly uncached) API reader, writes the cached
//     client.
//   - ServiceExternalAgentStore: HTTP to the service's guarded
//     /internal/v1/external-agents face. It never falls back to CRs: a
//     transport/5xx failure is returned to the caller, so the two backends
//     can never both claim authority.
//
// AGENTTEAMS_EXTERNAL_AGENT_BACKEND selects the implementation in app.go;
// the auth middleware, the /api/v1/agents handler, the EA grant helpers, the
// project-room invite syncer and the internal export all share the same
// instance.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var externalAgentResource = schema.GroupResource{Group: "agentteams.io", Resource: "externalagents"}

// CanonicalExternalAgentRole maps the controller's ExternalAgentRole slot
// ("assistant"/"worker") onto the role-model vocabulary ("secretary"/
// "worker") used by the service, the signed claims and the token-review
// identity. The controller keeps "assistant" in its authorization checks for
// backward compatibility; every outbound identity carries the canonical form
// so the service can distinguish a secretary (per-owner scope, cap write)
// from a worker (team rules).
func CanonicalExternalAgentRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case v1beta1.ExternalAgentRoleAssistant, externalAgentRoleSecretaryWire:
		return externalAgentRoleSecretaryWire
	case v1beta1.ExternalAgentRoleWorker:
		return v1beta1.ExternalAgentRoleWorker
	default:
		return strings.ToLower(strings.TrimSpace(role))
	}
}

// externalAgentRoleSecretaryWire is the service/canonical spelling of the
// secretary slot. The CRD and public API keep the legacy "assistant" value;
// the controller<->service boundary translates secretary<->assistant so
// clients, CRD validation and the controller's permission matrix
// (CallerIdentity.ExternalAgentRole == "assistant") stay unchanged.
const externalAgentRoleSecretaryWire = "secretary"

// externalAgentToServiceWire maps a controller/CR ExternalAgent document to
// the service's canonical role vocabulary before it is sent over the wire.
func externalAgentToServiceWire(obj *v1beta1.ExternalAgent) *v1beta1.ExternalAgent {
	if obj == nil {
		return nil
	}
	out := obj.DeepCopy()
	if out.Spec.Role == v1beta1.ExternalAgentRoleAssistant {
		out.Spec.Role = externalAgentRoleSecretaryWire
	}
	return out
}

// externalAgentFromServiceWire maps a service document back to the CR/public
// role vocabulary. Every read path (and the Create/Update responses) must run
// through it so the handler, authenticator and authorizer never see the
// service-only "secretary" value.
func externalAgentFromServiceWire(obj *v1beta1.ExternalAgent) *v1beta1.ExternalAgent {
	if obj == nil {
		return nil
	}
	if obj.Spec.Role == externalAgentRoleSecretaryWire {
		obj.Spec.Role = v1beta1.ExternalAgentRoleAssistant
	}
	return obj
}

// ExternalAgentLookup is the read/scope surface shared by the binding-token
// authenticator, the EA grant helpers, the project-room invite syncer and the
// internal export.
type ExternalAgentLookup interface {
	GetExternalAgent(ctx context.Context, name string) (*v1beta1.ExternalAgent, error)
	ListExternalAgents(ctx context.Context) ([]v1beta1.ExternalAgent, error)
	FindExternalAgentByBindingToken(ctx context.Context, hash string) (*v1beta1.ExternalAgent, error)
	ExternalAgentTeamScope(ctx context.Context, agent *v1beta1.ExternalAgent) ([]string, error)
	// ResolveExternalAgentOwner validates an assistant's owner Human and
	// returns its name. Worker callers never need it.
	ResolveExternalAgentOwner(ctx context.Context, agent *v1beta1.ExternalAgent) (string, error)
}

// ExternalAgentStore is the read/write surface used by the /api/v1/agents
// handler. It is the same persistence seam as ExternalAgentLookup plus the
// write operations the controller performs.
type ExternalAgentStore interface {
	ExternalAgentLookup
	CreateExternalAgent(ctx context.Context, obj *v1beta1.ExternalAgent) error
	UpdateExternalAgent(ctx context.Context, obj *v1beta1.ExternalAgent) error
	DeleteExternalAgent(ctx context.Context, obj *v1beta1.ExternalAgent) error
	// AddExternalAgentToTeamRoster appends the worker to the team's
	// authoritative externalAgentMembers roster (idempotent).
	AddExternalAgentToTeamRoster(ctx context.Context, teamName, agentName string) error
	// PruneExternalAgentFromTeamRosters drops the agent from every Team
	// roster that names it and returns how many rosters changed. The
	// caller runs it before deleting the agent so no roster is left
	// dangling. CR mode scans all Teams; the service mode prunes the
	// teams from the agent's scope plus its spec Team/DelegatedTeams.
	PruneExternalAgentFromTeamRosters(ctx context.Context, agent *v1beta1.ExternalAgent) (int, error)
}

// --- CR-backed implementation -------------------------------------------------

type crExternalAgentLookup struct {
	reader    client.Reader
	namespace string
}

// NewCRExternalAgentLookup returns the legacy CRD read/scope lookup. reader
// may be the uncached API reader so a just-created binding is visible in the
// same request chain.
func NewCRExternalAgentLookup(reader client.Reader, namespace string) ExternalAgentLookup {
	return &crExternalAgentLookup{reader: reader, namespace: namespace}
}

func (l *crExternalAgentLookup) GetExternalAgent(ctx context.Context, name string) (*v1beta1.ExternalAgent, error) {
	obj := &v1beta1.ExternalAgent{}
	if err := l.reader.Get(ctx, types.NamespacedName{Namespace: l.namespace, Name: name}, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

func (l *crExternalAgentLookup) ListExternalAgents(ctx context.Context) ([]v1beta1.ExternalAgent, error) {
	list := &v1beta1.ExternalAgentList{}
	if err := l.reader.List(ctx, list, client.InNamespace(l.namespace)); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (l *crExternalAgentLookup) FindExternalAgentByBindingToken(ctx context.Context, hash string) (*v1beta1.ExternalAgent, error) {
	items, err := l.ListExternalAgents(ctx)
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].Status.BindingTokenHash == hash {
			return &items[i], nil
		}
	}
	return nil, nil
}

func (l *crExternalAgentLookup) ExternalAgentTeamScope(ctx context.Context, agent *v1beta1.ExternalAgent) ([]string, error) {
	return ExternalAgentTeamScope(ctx, l.reader, l.namespace, agent)
}

// ResolveExternalAgentOwner is the CR-mode owner validation: the Human CR
// must exist, not be deleting, and be L1 (admin) or L2 (team).
func (l *crExternalAgentLookup) ResolveExternalAgentOwner(ctx context.Context, agent *v1beta1.ExternalAgent) (string, error) {
	if agent == nil {
		return "", fmt.Errorf("external agent is required")
	}
	name := strings.TrimSpace(agent.Spec.OwnerHuman)
	if name == "" {
		return "", fmt.Errorf("external agent has no ownerHuman binding")
	}
	var owner v1beta1.Human
	if err := l.reader.Get(ctx, types.NamespacedName{Namespace: l.namespace, Name: name}, &owner); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Errorf("external agent owner human %q not found", name)
		}
		return "", fmt.Errorf("get external agent owner human %q: %w", name, err)
	}
	if !owner.DeletionTimestamp.IsZero() {
		return "", fmt.Errorf("external agent owner human %q is being deleted", name)
	}
	if owner.Spec.PermissionLevel != 1 && owner.Spec.PermissionLevel != 2 {
		return "", fmt.Errorf("external agent owner human %q has unsupported permissionLevel %d (1=admin, 2=team)", name, owner.Spec.PermissionLevel)
	}
	return owner.Name, nil
}

// crExternalAgentStore is the CR-backed ExternalAgentStore. Reads go through
// the injected reader (uncached API reader when available); writes use the
// cached client.
type crExternalAgentStore struct {
	*crExternalAgentLookup
	client client.Client
}

// NewCRExternalAgentStore returns the legacy CRD implementation used when
// AGENTTEAMS_EXTERNAL_AGENT_BACKEND=cr (or auto without a service).
func NewCRExternalAgentStore(c client.Client, namespace string) ExternalAgentStore {
	return &crExternalAgentStore{
		crExternalAgentLookup: &crExternalAgentLookup{reader: c, namespace: namespace},
		client:                c,
	}
}

// NewCRExternalAgentStoreWithReader is NewCRExternalAgentStore with a
// separate (uncached) reader; externalAgentReader uses it so EA reads match
// the controller's existing APIReader behavior.
func NewCRExternalAgentStoreWithReader(reader client.Reader, writer client.Client, namespace string) ExternalAgentStore {
	if reader == nil {
		reader = writer
	}
	return &crExternalAgentStore{
		crExternalAgentLookup: &crExternalAgentLookup{reader: reader, namespace: namespace},
		client:                writer,
	}
}

func (s *crExternalAgentStore) CreateExternalAgent(ctx context.Context, obj *v1beta1.ExternalAgent) error {
	if s.client == nil {
		return fmt.Errorf("external agent create: controller client is not configured")
	}
	return s.client.Create(ctx, obj)
}

func (s *crExternalAgentStore) UpdateExternalAgent(ctx context.Context, obj *v1beta1.ExternalAgent) error {
	if s.client == nil {
		return fmt.Errorf("external agent update: controller client is not configured")
	}
	return s.client.Update(ctx, obj)
}

func (s *crExternalAgentStore) DeleteExternalAgent(ctx context.Context, obj *v1beta1.ExternalAgent) error {
	if s.client == nil {
		return fmt.Errorf("external agent delete: controller client is not configured")
	}
	return s.client.Delete(ctx, obj)
}

// AddExternalAgentToTeamRoster is the legacy Team CR roster update, retried on
// optimistic-concurrency conflicts.
func (s *crExternalAgentStore) AddExternalAgentToTeamRoster(ctx context.Context, teamName, agentName string) error {
	if s.client == nil {
		return fmt.Errorf("external agent roster update: controller client is not configured")
	}
	for attempt := 0; attempt < 5; attempt++ {
		var team v1beta1.Team
		if err := s.client.Get(ctx, types.NamespacedName{Name: teamName, Namespace: s.namespace}, &team); err != nil {
			return err
		}
		already := false
		for _, ref := range team.Spec.ExternalAgentMembers {
			if ref.Name == agentName {
				already = true
				break
			}
		}
		if already {
			return nil
		}
		team.Spec.ExternalAgentMembers = append(team.Spec.ExternalAgentMembers, v1beta1.TeamExternalAgentRef{
			Name: agentName, Role: v1beta1.ExternalAgentRoleWorker,
		})
		if err := s.client.Update(ctx, &team); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		return nil
	}
	return fmt.Errorf("update team %q roster: too many conflicts", teamName)
}

// PruneExternalAgentFromTeamRosters is the legacy Team CR roster prune:
// scan every Team and drop the agent, retrying on conflicts.
func (s *crExternalAgentStore) PruneExternalAgentFromTeamRosters(ctx context.Context, agent *v1beta1.ExternalAgent) (int, error) {
	if agent == nil {
		return 0, fmt.Errorf("external agent is required")
	}
	if s.client == nil {
		return 0, fmt.Errorf("external agent roster prune: controller client is not configured")
	}
	list := &v1beta1.TeamList{}
	if err := s.client.List(ctx, list, client.InNamespace(s.namespace)); err != nil {
		return 0, err
	}
	pruned := 0
	for i := range list.Items {
		updated, err := s.removeExternalAgentFromTeamRoster(ctx, list.Items[i].Name, agent.Name)
		if err != nil {
			return pruned, err
		}
		if updated {
			pruned++
		}
	}
	return pruned, nil
}

func (s *crExternalAgentStore) removeExternalAgentFromTeamRoster(ctx context.Context, teamName, agentName string) (bool, error) {
	for attempt := 0; attempt < 5; attempt++ {
		var team v1beta1.Team
		if err := s.client.Get(ctx, types.NamespacedName{Name: teamName, Namespace: s.namespace}, &team); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		refs := team.Spec.ExternalAgentMembers
		kept := make([]v1beta1.TeamExternalAgentRef, 0, len(refs))
		for _, ref := range refs {
			if ref.Name != agentName {
				kept = append(kept, ref)
			}
		}
		if len(kept) == len(refs) {
			return false, nil
		}
		team.Spec.ExternalAgentMembers = kept
		if err := s.client.Update(ctx, &team); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return false, err
		}
		return true, nil
	}
	return false, fmt.Errorf("update team %q roster: too many conflicts", teamName)
}

// --- service-backed implementation -------------------------------------------

// serviceExternalAgentStore persists EA state in agentteams-service through
// the guarded internal API. Failure is fail-closed: every non-2xx status is
// surfaced as an error and there is no CR fallback.
type serviceExternalAgentStore struct {
	baseURL string
	token   string
	client  *http.Client
	now     func() time.Time
	seq     atomic.Uint64
}

// NewServiceExternalAgentStore returns the service-backed store. Callers must
// supply a non-empty service URL and the shared internal token; app.go
// validates that for AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service.
func NewServiceExternalAgentStore(serviceURL, token string) ExternalAgentStore {
	return &serviceExternalAgentStore{
		baseURL: strings.TrimRight(strings.TrimSpace(serviceURL), "/"),
		token:   strings.TrimSpace(token),
		client:  &http.Client{Timeout: 10 * time.Second},
		now:     time.Now,
	}
}

func (s *serviceExternalAgentStore) requestURL(path string) string {
	return s.baseURL + path
}

func (s *serviceExternalAgentStore) requestID() string {
	// A per-request id is required by httpapi.InternalAuth. A random suffix
	// keeps concurrent controller replicas from colliding.
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("ea-%d-%s", s.seq.Add(1), hex.EncodeToString(b[:]))
}

func (s *serviceExternalAgentStore) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	if s.baseURL == "" || s.token == "" {
		return 0, nil, fmt.Errorf("external agent service backend is not configured (service URL and internal token are required)")
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.requestURL(path), reader)
	if err != nil {
		return 0, nil, fmt.Errorf("build external agent request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("X-AT-Timestamp", s.now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", s.requestID())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("external agent service request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("read external agent service response: %w", err)
	}
	return resp.StatusCode, raw, nil
}

func serviceExternalAgentError(status int, raw []byte, op, name string) error {
	detail := strings.TrimSpace(string(raw))
	if len(detail) > 512 {
		detail = detail[:512]
	}
	return fmt.Errorf("external agent service %s %q: HTTP %d: %s", op, name, status, detail)
}

func decodeServiceExternalAgent(raw []byte) (*v1beta1.ExternalAgent, error) {
	var obj v1beta1.ExternalAgent
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("decode external agent service response: %w", err)
	}
	return externalAgentFromServiceWire(&obj), nil
}

func (s *serviceExternalAgentStore) GetExternalAgent(ctx context.Context, name string) (*v1beta1.ExternalAgent, error) {
	status, raw, err := s.do(ctx, http.MethodGet, "/internal/v1/external-agents/"+url.PathEscape(name), nil)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
		return decodeServiceExternalAgent(raw)
	case http.StatusNotFound:
		return nil, apierrors.NewNotFound(externalAgentResource, name)
	default:
		return nil, serviceExternalAgentError(status, raw, "get", name)
	}
}

func (s *serviceExternalAgentStore) ListExternalAgents(ctx context.Context) ([]v1beta1.ExternalAgent, error) {
	status, raw, err := s.do(ctx, http.MethodGet, "/internal/v1/external-agents", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, serviceExternalAgentError(status, raw, "list", "")
	}
	var list v1beta1.ExternalAgentList
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decode external agent service list: %w", err)
	}
	for i := range list.Items {
		externalAgentFromServiceWire(&list.Items[i])
	}
	return list.Items, nil
}

func (s *serviceExternalAgentStore) FindExternalAgentByBindingToken(ctx context.Context, hash string) (*v1beta1.ExternalAgent, error) {
	status, raw, err := s.do(ctx, http.MethodGet, "/internal/v1/external-agent-bindings/"+url.PathEscape(hash), nil)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
		return decodeServiceExternalAgent(raw)
	case http.StatusNotFound:
		return nil, nil
	default:
		return nil, serviceExternalAgentError(status, raw, "find-by-binding-token", "")
	}
}

type serviceExternalAgentScope struct {
	Agent      string   `json:"agent"`
	Role       string   `json:"role"`
	OwnerHuman string   `json:"ownerHuman"`
	Teams      []string `json:"teams"`
}

func (s *serviceExternalAgentStore) fetchScope(ctx context.Context, name string) (*serviceExternalAgentScope, error) {
	status, raw, err := s.do(ctx, http.MethodGet, "/internal/v1/external-agents/"+url.PathEscape(name)+"/scope", nil)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
		var scope serviceExternalAgentScope
		if err := json.Unmarshal(raw, &scope); err != nil {
			return nil, fmt.Errorf("decode external agent scope: %w", err)
		}
		return &scope, nil
	case http.StatusNotFound:
		return nil, fmt.Errorf("external agent %q not found: %w", name, apierrors.NewNotFound(externalAgentResource, name))
	default:
		return nil, serviceExternalAgentError(status, raw, "scope", name)
	}
}

func (s *serviceExternalAgentStore) ExternalAgentTeamScope(ctx context.Context, agent *v1beta1.ExternalAgent) ([]string, error) {
	if agent == nil {
		return nil, fmt.Errorf("external agent is required")
	}
	scope, err := s.fetchScope(ctx, agent.Name)
	if err != nil {
		return nil, err
	}
	return scope.Teams, nil
}

func (s *serviceExternalAgentStore) ResolveExternalAgentOwner(ctx context.Context, agent *v1beta1.ExternalAgent) (string, error) {
	if agent == nil {
		return "", fmt.Errorf("external agent is required")
	}
	scope, err := s.fetchScope(ctx, agent.Name)
	if err != nil {
		return "", err
	}
	owner := strings.TrimSpace(scope.OwnerHuman)
	if owner == "" {
		return "", fmt.Errorf("external agent %q has no ownerHuman binding", agent.Name)
	}
	return owner, nil
}

func (s *serviceExternalAgentStore) CreateExternalAgent(ctx context.Context, obj *v1beta1.ExternalAgent) error {
	if obj == nil {
		return fmt.Errorf("external agent create: nil object")
	}
	body, err := json.Marshal(externalAgentToServiceWire(obj))
	if err != nil {
		return fmt.Errorf("encode external agent: %w", err)
	}
	status, raw, err := s.do(ctx, http.MethodPost, "/internal/v1/external-agents", body)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		updated, derr := decodeServiceExternalAgent(raw)
		if derr != nil {
			return derr
		}
		*obj = *updated
		return nil
	case http.StatusConflict:
		return apierrors.NewAlreadyExists(externalAgentResource, obj.Name)
	default:
		return serviceExternalAgentError(status, raw, "create", obj.Name)
	}
}

func (s *serviceExternalAgentStore) UpdateExternalAgent(ctx context.Context, obj *v1beta1.ExternalAgent) error {
	if obj == nil {
		return fmt.Errorf("external agent update: nil object")
	}
	body, err := json.Marshal(externalAgentToServiceWire(obj))
	if err != nil {
		return fmt.Errorf("encode external agent: %w", err)
	}
	status, raw, err := s.do(ctx, http.MethodPut, "/internal/v1/external-agents/"+url.PathEscape(obj.Name), body)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		updated, derr := decodeServiceExternalAgent(raw)
		if derr != nil {
			return derr
		}
		*obj = *updated
		return nil
	case http.StatusConflict:
		return apierrors.NewConflict(externalAgentResource, obj.Name, fmt.Errorf("external agent version conflict"))
	case http.StatusNotFound:
		return apierrors.NewNotFound(externalAgentResource, obj.Name)
	default:
		return serviceExternalAgentError(status, raw, "update", obj.Name)
	}
}

func (s *serviceExternalAgentStore) DeleteExternalAgent(ctx context.Context, obj *v1beta1.ExternalAgent) error {
	if obj == nil {
		return fmt.Errorf("external agent delete: nil object")
	}
	status, raw, err := s.do(ctx, http.MethodDelete, "/internal/v1/external-agents/"+url.PathEscape(obj.Name), nil)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return apierrors.NewNotFound(externalAgentResource, obj.Name)
	default:
		return serviceExternalAgentError(status, raw, "delete", obj.Name)
	}
}

func (s *serviceExternalAgentStore) AddExternalAgentToTeamRoster(ctx context.Context, teamName, agentName string) error {
	body, err := json.Marshal(map[string]string{"agent": agentName})
	if err != nil {
		return err
	}
	status, raw, err := s.do(ctx, http.MethodPost, "/internal/v1/teams/"+url.PathEscape(teamName)+"/external-agents", body)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		return nil
	default:
		return serviceExternalAgentError(status, raw, "add-roster", teamName)
	}
}

// PruneExternalAgentFromTeamRosters prunes the service-side rosters.
// The teams that can name the agent are its scope teams (worker: its
// Team; secretary: its delegated teams) plus the spec Team /
// DelegatedTeams, which cover a roster entry written before the scope
// was projected. A 404 from a single team (projection not present, or
// the agent was never in that roster) is idempotent and ignored; any
// other failure aborts so the delete does not leave a dangling roster.
func (s *serviceExternalAgentStore) PruneExternalAgentFromTeamRosters(ctx context.Context, agent *v1beta1.ExternalAgent) (int, error) {
	if agent == nil {
		return 0, fmt.Errorf("external agent is required")
	}
	teams := make([]string, 0, 4)
	seen := make(map[string]struct{})
	addTeam := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		teams = append(teams, name)
	}
	scope, scopeErr := s.fetchScope(ctx, agent.Name)
	if scopeErr == nil {
		for _, team := range scope.Teams {
			addTeam(team)
		}
	}
	addTeam(agent.Spec.Team)
	for _, team := range agent.Spec.DelegatedTeams {
		addTeam(team)
	}
	if len(teams) == 0 && scopeErr != nil {
		return 0, scopeErr
	}
	pruned := 0
	for _, team := range teams {
		if err := s.removeExternalAgentFromTeamRoster(ctx, team, agent.Name); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return pruned, err
		}
		pruned++
	}
	return pruned, nil
}

func (s *serviceExternalAgentStore) removeExternalAgentFromTeamRoster(ctx context.Context, teamName, agentName string) error {
	status, raw, err := s.do(ctx, http.MethodDelete,
		"/internal/v1/teams/"+url.PathEscape(teamName)+"/external-agents/"+url.PathEscape(agentName), nil)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusNotFound:
		return apierrors.NewNotFound(externalAgentResource, teamName)
	default:
		return serviceExternalAgentError(status, raw, "remove-roster", teamName)
	}
}
