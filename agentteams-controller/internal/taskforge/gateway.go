package taskforge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"strings"
	"time"
)

type claimsKey struct{}

func WithClaims(ctx context.Context, c Claims) context.Context {
	return context.WithValue(ctx, claimsKey{}, c)
}

func ClaimsFromContext(ctx context.Context) (Claims, bool) {
	c, ok := ctx.Value(claimsKey{}).(Claims)
	return c, ok
}

type Gateway struct {
	Client *Client
	Health *HealthCache
	// Audience is the configured v1 claims audience for the service
	// (cfg.TaskForgeClaimsAudience). Set once at construction; the health
	// probe mints its claims against it so the probe stays valid when the
	// service disables legacy (v0) claims. Empty keeps the legacy probe.
	Audience string
	Now      func() time.Time
}

func NewGateway(client *Client) *Gateway {
	if client == nil {
		return nil
	}
	return &Gateway{Client: client, Health: &HealthCache{Client: client, TTL: 5 * time.Second}}
}

var resourceID = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")

var queryWhitelist = map[string]bool{
	"limit": true, "before": true, "after": true, "status": true, "include": true,
	"project_uid": true, "subject_type": true, "subject_id": true,
	"owner_scope": true, "owner_team_id": true, "kind": true, "module": true,
	// read-scope filter parameters accepted by the service
	// task-module list/feed handlers but previously dropped here (the
	// service ignores unknown parameters per endpoint). Authorization is
	// enforced service-side per endpoint (e.g. list() requires a
	// non-admin's team_id to match its own team), so forwarding these
	// does not widen the privilege surface.
	"assignee_id": true, "parent_task_id": true, "team_id": true,
	"roots_only": true, "task_id": true, "team_uid": true, "recursive": true,
	"group": true, "depth": true, "kinds": true, "path": true, "q": true, "mode": true,
	"tasks": true, "caller_team_uid": true, "cursor": true,
	// R3 artifact registry project read: offset paging alongside limit.
	"offset": true,
	// 1412 §4.4 outbox cursor face: since resumes the memory
	// event stream at the caller's last consumed seq.
	"since": true,
	// ATHP-MODEL model-catalog read filters (service-side exact matches).
	"provider": true, "model": true, "templateId": true,
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/taskforge/tasks", g.forward("GET", "/internal/v1/tasks"))
	// Kernel adapter create lane. This is deliberately separate from the
	// task/v1 protocol create at POST /api/v1/tasks: the adapter creates
	// agent-authored service rows with leader-chosen ids, while the protocol
	// handler owns the human-facing provenance/receipt path on R1 stacks.
	mux.HandleFunc("POST /api/v1/taskforge/kernel/tasks", g.forward("POST", "/internal/v1/tasks"))
	mux.HandleFunc("GET /api/v1/tasks", g.forward("GET", "/internal/v1/tasks"))
	mux.HandleFunc("GET /api/v1/tasks/{id}", g.forward("GET", "/internal/v1/tasks/%s"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/claim", g.forward("POST", "/internal/v1/tasks/%s/claim"))
	// The public submit body is the CLI contract (camelCase): summary/status/
	// report/artifacts. The service transition wire spells them result_status/
	// result/report/artifacts. The gateway forwards the caller body verbatim,
	// so an un-adapted submit lost `status` (the service defaulted an empty
	// result_status to SUCCESS) and `summary` (no service column). Normalize at
	// this compatibility boundary, like accept/reject.
	mux.HandleFunc("POST /api/v1/tasks/{id}/submit", g.forwardBody("POST", "/internal/v1/tasks/%s/submit", publicSubmitBody))
	mux.HandleFunc("POST /api/v1/tasks/{id}/complete", g.forward("POST", "/internal/v1/tasks/%s/complete"))
	// Accept/reject carry the review identity. The public CLI protocol spells it
	// camelCase (submissionId/note) while the TaskForge service transition wire is
	// snake_case (submission_id/reason); the gateway forwards the caller body
	// verbatim, so an un-adapted request reached the service without a submission
	// identity and was rejected with 409 submission_identity_required. Normalize at
	// this compatibility boundary so both spellings work on every cutover stack.
	mux.HandleFunc("POST /api/v1/tasks/{id}/accept", g.forwardBody("POST", "/internal/v1/tasks/%s/accept", publicTransitionBody))
	mux.HandleFunc("POST /api/v1/tasks/{id}/reject", g.forwardBody("POST", "/internal/v1/tasks/%s/reject", publicTransitionBody))
	mux.HandleFunc("POST /api/v1/tasks/{id}/cancel", g.forward("POST", "/internal/v1/tasks/%s/cancel"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/block", g.forward("POST", "/internal/v1/tasks/%s/block"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/unblock", g.forward("POST", "/internal/v1/tasks/%s/unblock"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/approvals", g.forward("POST", "/internal/v1/tasks/%s/approvals"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/checkpoints", g.forward("POST", "/internal/v1/tasks/%s/checkpoints"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/checklist", g.forward("POST", "/internal/v1/tasks/%s/checklist"))
	mux.HandleFunc("GET /api/v1/tasks/{id}/checklist", g.forward("GET", "/internal/v1/tasks/%s/checklist"))
	mux.HandleFunc("GET /api/v1/tasks/{id}/checkpoints/{cid}", g.checkpoint)
	mux.HandleFunc("POST /api/v1/tasks/{id}/checkpoints/{cid}", g.checkpoint)

	mux.HandleFunc("POST /api/v1/tasks/{id}/renew", g.forward("POST", "/internal/v1/tasks/%s/renew"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/attention", g.forward("POST", "/internal/v1/tasks/%s/attention"))
	mux.HandleFunc("GET /api/v1/tasks/{id}/attention", g.forward("GET", "/internal/v1/tasks/%s/attention"))
	// TH-4 resolve, task-scoped face: the TaskForge task module owns the
	// work.attention_records row when the controller routes tasks through
	// the service; the earlier project-scoped dashboard resolve endpoint is
	// retired and this task-level route is the resolve face.
	mux.HandleFunc("POST /api/v1/tasks/{id}/attention/resolve", g.forward("POST", "/internal/v1/tasks/%s/attention/resolve"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/reviews", g.forward("POST", "/internal/v1/tasks/%s/reviews"))
	mux.HandleFunc("GET /api/v1/tasks/{id}/reviews", g.forward("GET", "/internal/v1/tasks/%s/reviews"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/restore", g.forward("POST", "/internal/v1/tasks/%s/restore"))
	mux.HandleFunc("GET /api/v1/tasks/{id}/timeline", g.forward("GET", "/internal/v1/tasks/%s/timeline"))
	mux.HandleFunc("GET /api/v1/tasks/{id}/checkpoints", g.forward("GET", "/internal/v1/tasks/%s/checkpoints"))
	mux.HandleFunc("GET /api/v1/tasks/{id}/artifacts", g.forward("GET", "/internal/v1/tasks/%s/artifacts"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/progress", g.forward("POST", "/internal/v1/tasks/%s/progress"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/artifacts", g.forward("POST", "/internal/v1/tasks/%s/artifacts"))
	mux.HandleFunc("GET /api/v1/loops", g.forward("GET", "/internal/v1/loops"))
	mux.HandleFunc("GET /api/v1/loops/{name}", g.forward("GET", "/internal/v1/loops/%s"))
	mux.HandleFunc("GET /api/v1/events", g.forward("GET", "/internal/v1/events"))
	mux.HandleFunc("GET /api/v1/approvals", g.forward("GET", "/internal/v1/approvals"))
	mux.HandleFunc("GET /api/v1/approvals/{id}", g.forward("GET", "/internal/v1/approvals/%s"))
	mux.HandleFunc("GET /api/v1/config/providers", g.forward("GET", "/internal/v1/config/providers"))
	mux.HandleFunc("POST /api/v1/config/providers", g.forward("POST", "/internal/v1/config/providers"))
	mux.HandleFunc("GET /api/v1/config/routes", g.forward("GET", "/internal/v1/config/routes"))
	mux.HandleFunc("POST /api/v1/config/routes", g.forward("POST", "/internal/v1/config/routes"))
	mux.HandleFunc("GET /api/v1/config/grants", g.forward("GET", "/internal/v1/config/grants"))
	mux.HandleFunc("POST /api/v1/config/grants", g.forward("POST", "/internal/v1/config/grants"))
	mux.HandleFunc("GET /api/v1/config/mcp-servers", g.forward("GET", "/internal/v1/config/mcp-servers"))
	mux.HandleFunc("POST /api/v1/config/mcp-servers", g.forward("POST", "/internal/v1/config/mcp-servers"))
	mux.HandleFunc("GET /api/v1/config/module-pins", g.forward("GET", "/internal/v1/config/module-pins"))
	mux.HandleFunc("GET /api/v1/config/runtime/surfaces", g.forward("GET", "/internal/v1/config/runtime/surfaces"))
	mux.HandleFunc("POST /api/v1/config/runtime/surfaces", g.forward("POST", "/internal/v1/config/runtime/surfaces"))
	mux.HandleFunc("GET /api/v1/config/runtime/defaults", g.forward("GET", "/internal/v1/config/runtime/defaults"))
	mux.HandleFunc("POST /api/v1/config/runtime/defaults", g.forward("POST", "/internal/v1/config/runtime/defaults"))
	mux.HandleFunc("GET /api/v1/config/policies", g.forward("GET", "/internal/v1/config/policies"))
	mux.HandleFunc("POST /api/v1/config/policies", g.forward("POST", "/internal/v1/config/policies"))
	mux.HandleFunc("GET /api/v1/config/channels", g.forward("GET", "/internal/v1/config/channels"))
	mux.HandleFunc("POST /api/v1/config/channels", g.forward("POST", "/internal/v1/config/channels"))
	mux.HandleFunc("GET /api/v1/config/features", g.forward("GET", "/internal/v1/config/features"))
	mux.HandleFunc("POST /api/v1/config/features", g.forward("POST", "/internal/v1/config/features"))
	mux.HandleFunc("GET /api/v1/operations", g.forward("GET", "/internal/v1/operations"))
	mux.HandleFunc("POST /api/v1/approvals/{id}", g.decideApproval)
	// cutover routes: registered here so the double-mux path can reach
	// the task module; the outer router only exposes them when the cutover
	// flag is on.
	mux.HandleFunc("GET /api/v1/projects", g.forward("GET", "/internal/v1/projects"))
	mux.HandleFunc("POST /api/v1/projects", g.forward("POST", "/internal/v1/projects"))
	mux.HandleFunc("GET /api/v1/projects/{id}", g.forward("GET", "/internal/v1/projects/%s"))
	mux.HandleFunc("GET /api/v1/knowledge/scopes", g.forward("GET", "/internal/v1/knowledge/scopes"))
	mux.HandleFunc("GET /api/v1/knowledge/{scope}/tree", g.forwardKnowledge("GET", "/internal/v1/knowledge/%s/tree"))
	mux.HandleFunc("GET /api/v1/knowledge/{scope}/graph", g.forwardKnowledge("GET", "/internal/v1/knowledge/%s/graph"))
	mux.HandleFunc("GET /api/v1/knowledge/{scope}/content", g.forwardKnowledge("GET", "/internal/v1/knowledge/%s/content"))
	mux.HandleFunc("GET /api/v1/knowledge/{scope}/search", g.forwardKnowledge("GET", "/internal/v1/knowledge/%s/search"))
	mux.HandleFunc("POST /api/v1/knowledge/{scope}/reindex", g.forwardKnowledge("POST", "/internal/v1/knowledge/%s/reindex"))
	// Memory API (W1 public face over the service's internal memory gateway).
	// The anchor id is a unified scope id (human:/team:/agent:/project:), so it
	// needs the same colon-tolerant validation as knowledge scopes.
	mux.HandleFunc("GET /api/v1/memory/anchors", g.forward("GET", "/internal/v1/mem/anchors"))
	mux.HandleFunc("GET /api/v1/memory/backend", g.forward("GET", "/internal/v1/mem/backend"))
	mux.HandleFunc("POST /api/v1/memory/anchors/{anchor}/entries", g.forwardMemoryAnchor("POST", "/internal/v1/mem/anchors/%s/entries"))
	mux.HandleFunc("GET /api/v1/memory/anchors/{anchor}/entries", g.forwardMemoryAnchor("GET", "/internal/v1/mem/anchors/%s/entries"))
	mux.HandleFunc("PUT /api/v1/memory/anchors/{anchor}/entries/{id}", g.forwardMemoryAnchor("PUT", "/internal/v1/mem/anchors/%s/entries/%s"))
	mux.HandleFunc("DELETE /api/v1/memory/anchors/{anchor}/entries/{id}", g.forwardMemoryAnchor("DELETE", "/internal/v1/mem/anchors/%s/entries/%s"))
	mux.HandleFunc("POST /api/v1/memory/anchors/{anchor}/entries/{id}/restore", g.forwardMemoryAnchor("POST", "/internal/v1/mem/anchors/%s/entries/%s/restore"))
	mux.HandleFunc("GET /api/v1/memory/anchors/{anchor}/export", g.forwardMemoryAnchor("GET", "/internal/v1/mem/anchors/%s/export"))
	// 1412 §5.3 contribution + promotion face: immutable PC
	// source capture and the explicit promote act (source → team fact +
	// memory_promotions row + memory.promotion.created event).
	mux.HandleFunc("POST /api/v1/memory/anchors/{anchor}/contributions", g.forwardMemoryAnchor("POST", "/internal/v1/mem/anchors/%s/contributions"))
	mux.HandleFunc("POST /api/v1/memory/anchors/{anchor}/promote", g.forwardMemoryAnchor("POST", "/internal/v1/mem/anchors/%s/promote"))
	// 1412 §4.4 outbox cursor face: since=last consumed seq,
	// limit caps the page; the service scopes rows by actor claims and
	// answers 410 once the cursor leaves the retention window.
	mux.HandleFunc("GET /api/v1/memory/events", g.forward("GET", "/internal/v1/mem/events"))
	// 1412 §4.1 L196 + §4.4 L227/L231 async export job face:
	// POST creates a pending export job (202 + job_id, optional
	// {"format":"json"|"markdown"} body); GET reads the job's state
	// machine (pending|running|done|failed + object_key/sha256). The
	// service enforces the actor -> anchor policy end to end (W1
	// isolation: a job on an anchor the caller may not name answers 404).
	mux.HandleFunc("POST /api/v1/memory/anchors/{anchor}/export", g.forwardMemoryAnchor("POST", "/internal/v1/mem/anchors/%s/export"))
	mux.HandleFunc("GET /api/v1/memory/exports/{job_id}", g.forward("GET", "/internal/v1/mem/exports/%s"))
	// 1412 §4.1 single-entry read + dedicated search face:
	// GET entries/{id} reads one live entry by platform id (404 when
	// forgotten or under another anchor); GET search is the design's
	// q + mode=keyword|hybrid route (keyword maps to PC FTS "text",
	// hybrid to PC "hybrid"; unknown modes are 400 from the service).
	mux.HandleFunc("GET /api/v1/memory/anchors/{anchor}/entries/{id}", g.forwardMemoryAnchor("GET", "/internal/v1/mem/anchors/%s/entries/%s"))
	mux.HandleFunc("GET /api/v1/memory/anchors/{anchor}/search", g.forwardMemoryAnchor("GET", "/internal/v1/mem/anchors/%s/search"))
	// 1412 §4.3 Ops face: L1-only deployment/status routes;
	// the service enforces the L1 requirement (non-L1 -> 403 forbidden).
	mux.HandleFunc("GET /api/v1/ops/memory/backends", g.forward("GET", "/internal/v1/mem/ops/backends"))
	mux.HandleFunc("GET /api/v1/ops/memory/anchors/{anchor}", g.forwardMemoryAnchor("GET", "/internal/v1/mem/ops/anchors/%s"))
	mux.HandleFunc("POST /api/v1/ops/memory/upgrade-check", g.forward("POST", "/internal/v1/mem/ops/upgrade-check"))
	mux.HandleFunc("GET /api/v1/model-catalog", g.forward("GET", "/internal/v1/model-catalog"))
	// Per-human workbench project organization (groups/assignments/archive/
	// sort, If-Match CAS on PUT). The service derives the owner from the
	// signed claims; the controller only forwards the generic request.
	mux.HandleFunc("GET /api/v1/project-org", g.forward("GET", "/internal/v1/project-org"))
	mux.HandleFunc("PUT /api/v1/project-org", g.forward("PUT", "/internal/v1/project-org"))
	mux.HandleFunc("GET /api/v1/projects/{id}/nodes", g.forward("GET", "/internal/v1/projects/%s/nodes"))
	// R3 artifact registry: project-scope + task-scope declarations, newest
	// first, limit/offset paged (read-only; service-enabled on cutover stacks).
	mux.HandleFunc("GET /api/v1/projects/{id}/artifacts", g.forward("GET", "/internal/v1/projects/%s/artifacts"))
	mux.HandleFunc("POST /api/v1/projects/{id}/nodes", g.forward("POST", "/internal/v1/projects/%s/nodes"))
	mux.HandleFunc("DELETE /api/v1/projects/{id}/nodes/{nodeId}", g.forward("DELETE", "/internal/v1/projects/%s/nodes/%s"))
	mux.HandleFunc("GET /api/v1/projects/{id}/acl", g.forward("GET", "/internal/v1/projects/%s/acl"))
	mux.HandleFunc("PUT /api/v1/projects/{id}/acl", g.forward("PUT", "/internal/v1/projects/%s/acl"))
	mux.HandleFunc("POST /api/v1/projects/{id}/acl", g.forward("POST", "/internal/v1/projects/%s/acl"))
	mux.HandleFunc("PATCH /api/v1/projects/{id}/acl/{principal_type}/{principal_uid}", g.forward("PATCH", "/internal/v1/projects/%s/acl/%s/%s"))
	mux.HandleFunc("DELETE /api/v1/projects/{id}/acl/{principal_type}/{principal_uid}", g.forward("DELETE", "/internal/v1/projects/%s/acl/%s/%s"))
	mux.HandleFunc("POST /api/v1/projects/{id}/acl/transfer-owner", g.forward("POST", "/internal/v1/projects/%s/acl/transfer-owner"))
	mux.HandleFunc("POST /api/v1/projects/{id}/acl/leave", g.forward("POST", "/internal/v1/projects/%s/acl/leave"))
	mux.HandleFunc("POST /api/v1/projects/{id}/pause", g.forward("POST", "/internal/v1/projects/%s/pause"))
	mux.HandleFunc("POST /api/v1/projects/{id}/resume", g.forward("POST", "/internal/v1/projects/%s/resume"))
	mux.HandleFunc("POST /api/v1/projects/{id}/complete", g.forward("POST", "/internal/v1/projects/%s/complete"))
	mux.HandleFunc("POST /api/v1/projects/{id}/replan", g.forward("POST", "/internal/v1/projects/%s/replan"))
	mux.HandleFunc("POST /api/v1/projects/{id}/cancel", g.forward("POST", "/internal/v1/projects/%s/cancel"))
	// project meta commit (If-Match CAS at the service).
	mux.HandleFunc("PUT /api/v1/projects/{id}/meta", g.forward("PUT", "/internal/v1/projects/%s/meta"))
	// (a): task meta commit — the task-side mirror of the project
	// meta forward above. If-Match passes through verbatim (decimal row
	// version or document ETag; the service's dual-mode CAS resolves it).
	// Without this route the external PUT /tasks/{id}/meta has no
	// service-forward branch on the cutover stack (BUG-②: every write
	// 404'd for service-first tasks).
	mux.HandleFunc("PUT /api/v1/tasks/{id}/meta", g.forward("PUT", "/internal/v1/tasks/%s/meta"))
	mux.HandleFunc("POST /api/v1/tasks", g.forward("POST", "/internal/v1/tasks"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/prepare", g.forward("POST", "/internal/v1/tasks/%s/prepare"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/assign", g.forward("POST", "/internal/v1/tasks/%s/assign"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/start", g.forward("POST", "/internal/v1/tasks/%s/start"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/reassign", g.forward("POST", "/internal/v1/tasks/%s/reassign"))
	// workflow/workstream surface (89-op catalog parity). The service
	// enforces the project ACL and team partition end to end; the controller
	// gate stays team-level.
	mux.HandleFunc("GET /api/v1/workflows/{id}", g.forward("GET", "/internal/v1/workflows/%s"))
	mux.HandleFunc("GET /api/v1/workflows/{id}/events", g.forward("GET", "/internal/v1/workflows/%s/events"))
	mux.HandleFunc("GET /api/v1/workflows/{id}/workstreams", g.forward("GET", "/internal/v1/workflows/%s/workstreams"))
	mux.HandleFunc("GET /api/v1/workflows/{id}/workstreams/{name}", g.workstreamGet)
	mux.HandleFunc("GET /api/v1/workstreams/{id}/{name}/events", g.workstreamEvents)
	mux.HandleFunc("GET /api/v1/workflows/{id}/approvals", g.forward("GET", "/internal/v1/workflows/%s/approvals"))
	mux.HandleFunc("POST /api/v1/workflows/{id}/approvals", g.forward("POST", "/internal/v1/workflows/%s/approvals"))
	mux.HandleFunc("GET /api/v1/workflows/{id}/checkpoints", g.forward("GET", "/internal/v1/workflows/%s/checkpoints"))
	mux.HandleFunc("POST /api/v1/workflows/{id}/checkpoints", g.forward("POST", "/internal/v1/workflows/%s/checkpoints"))
	mux.HandleFunc("POST /api/v1/workflows/{id}/sync", g.forward("POST", "/internal/v1/workflows/%s/sync"))
	mux.HandleFunc("POST /api/v1/workflows/{id}/instantiate", g.forward("POST", "/internal/v1/workflows/%s/instantiate"))
	mux.HandleFunc("POST /api/v1/workflows/{id}/upgrade-template", g.forward("POST", "/internal/v1/workflows/%s/upgrade-template"))
	mux.HandleFunc("GET /api/v1/workflows/templates", g.forward("GET", "/internal/v1/workflows/templates"))
	mux.HandleFunc("POST /api/v1/workflows/templates", g.forward("POST", "/internal/v1/workflows/templates"))
	mux.HandleFunc("GET /api/v1/workflows/templates/{id}/versions/{name}", g.templateVersion)
	mux.HandleFunc("POST /api/v1/workflows/templates/{id}/publish", g.forward("POST", "/internal/v1/workflows/templates/%s/publish"))
	// loop write surface + occurrences (CreateLoop parity).
	mux.HandleFunc("POST /api/v1/loops", g.forward("POST", "/internal/v1/loops"))
	mux.HandleFunc("POST /api/v1/loops/{name}/pause", g.forward("POST", "/internal/v1/loops/%s/pause"))
	mux.HandleFunc("POST /api/v1/loops/{name}/resume", g.forward("POST", "/internal/v1/loops/%s/resume"))
	mux.HandleFunc("POST /api/v1/loops/{name}/trigger", g.forward("POST", "/internal/v1/loops/%s/trigger"))
	mux.HandleFunc("GET /api/v1/loops/{name}/occurrences", g.forward("GET", "/internal/v1/loops/%s/occurrences"))
	mux.HandleFunc("POST /api/v1/loops/{name}/occurrences/{oid}/status", g.loopOccurrenceStatus)
	mux.HandleFunc("GET /api/v1/loops/{name}/iterations", g.forward("GET", "/internal/v1/loops/%s/iterations"))
	mux.HandleFunc("GET /api/v1/occurrences/{oid}", g.forward("GET", "/internal/v1/occurrences/%s"))
	// event publish + legacy import surface.
	mux.HandleFunc("POST /api/v1/events", g.forward("POST", "/internal/v1/events"))
	mux.HandleFunc("POST /api/v1/imports/legacy", g.forward("POST", "/internal/v1/imports/legacy"))
	mux.HandleFunc("GET /api/v1/imports", g.forward("GET", "/internal/v1/imports"))
	mux.HandleFunc("GET /api/v1/imports/{id}", g.forward("GET", "/internal/v1/imports/%s"))
	mux.HandleFunc("POST /api/v1/imports/{id}/rollback", g.forward("POST", "/internal/v1/imports/%s/rollback"))
	mux.HandleFunc("GET /api/v1/imports/{id}/conflicts", g.forward("GET", "/internal/v1/imports/%s/conflicts"))
	// review-gate surface + reopen (/ parity).
	mux.HandleFunc("PUT /api/v1/tasks/{id}/review-gate", g.forward("PUT", "/internal/v1/tasks/%s/review-gate"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/review-gate/start", g.forward("POST", "/internal/v1/tasks/%s/review-gate/start"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/review-gate/votes", g.forward("POST", "/internal/v1/tasks/%s/review-gate/votes"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/review-gate/decide", g.forward("POST", "/internal/v1/tasks/%s/review-gate/decide"))
	mux.HandleFunc("GET /api/v1/tasks/{id}/review-gate", g.forward("GET", "/internal/v1/tasks/%s/review-gate"))
	mux.HandleFunc("POST /api/v1/tasks/{id}/reopen", g.forward("POST", "/internal/v1/tasks/%s/reopen"))
	// MFGraph read surface (artifacts: project tree / file list / file
	// content). The path remainder is the MFGraph backend API path (opaque);
	// the service-side module proxy applies the MFGraph authz end to end.
	// module event history (artifacts discovery; exact path beats the
	// {rest...} wildcard in Go mux ranking).
	mux.HandleFunc("GET /api/v1/mfgraph/events", g.mfgraphEvents)
	mux.HandleFunc("GET /api/v1/mfgraph/{rest...}", g.mfgraph)
	mux.HandleFunc("GET /api/v1/runner-modules/taskforge/status", g.status)
	mux.HandleFunc("POST /api/v1/runner-modules/taskforge/update", g.forward("POST", "/internal/v1/self/update"))
	mux.HandleFunc("GET /api/v1/runner-modules/{name}/modules", g.runnerModules)
	mux.HandleFunc("POST /api/v1/runner-modules/{name}/rollback", g.forward("POST", "/internal/v1/self/rollback"))
	return mux
}

func (g *Gateway) decideApproval(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !strings.HasSuffix(id, ":decide") {
		writeGatewayError(w, http.StatusNotFound, "not_found", "use /api/v1/approvals/{id}:decide")
		return
	}
	id = strings.TrimSuffix(id, ":decide")
	if !resourceID.MatchString(id) {
		writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid approval id")
		return
	}
	g.proxy(w, r, "POST", "/internal/v1/approvals/"+id+":decide")
}

// checkpoint forwards task checkpoint create/list/get and restore. The
// external restore spelling is /checkpoints/{cid}:restore (21 contract). The
// suffix is stripped for id validation, then re-attached on the internal path
// because the task module's restore endpoint requires the suffixed cid (same
// strip-validate-re-attach pattern as decideApproval).
func (g *Gateway) checkpoint(w http.ResponseWriter, r *http.Request) {
	id, cid := r.PathValue("id"), r.PathValue("cid")
	isRestore := strings.HasSuffix(cid, ":restore")
	cid = strings.TrimSuffix(cid, ":restore")
	if !resourceID.MatchString(id) || !resourceID.MatchString(cid) {
		writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid checkpoint id")
		return
	}
	target := "/internal/v1/tasks/" + id + "/checkpoints/" + cid
	if isRestore {
		target += ":restore"
	}
	g.proxy(w, r, r.Method, target)
}

// workstreamGet forwards the team-scoped workstream read (workflow uid +
// team). Dedicated handler because the path carries two wildcards in
// forward's id-then-name collection order.
func (g *Gateway) workstreamGet(w http.ResponseWriter, r *http.Request) {
	id, name := r.PathValue("id"), r.PathValue("name")
	if !resourceID.MatchString(id) || !resourceID.MatchString(name) {
		writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid workflow id or team")
		return
	}
	g.proxy(w, r, r.Method, "/internal/v1/workflows/"+id+"/workstreams/"+name)
}

// workstreamEvents forwards the workstream event timeline (top-level
// literal route; see the service-side ServeMux conflict note).
func (g *Gateway) workstreamEvents(w http.ResponseWriter, r *http.Request) {
	id, name := r.PathValue("id"), r.PathValue("name")
	if !resourceID.MatchString(id) || !resourceID.MatchString(name) {
		writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid workflow id or team")
		return
	}
	g.proxy(w, r, r.Method, "/internal/v1/workstreams/"+id+"/"+name+"/events")
}

// templateVersion forwards the template version read (template id + version).
func (g *Gateway) templateVersion(w http.ResponseWriter, r *http.Request) {
	id, name := r.PathValue("id"), r.PathValue("name")
	if !resourceID.MatchString(id) || !resourceID.MatchString(name) {
		writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid template id or version")
		return
	}
	g.proxy(w, r, r.Method, "/internal/v1/workflows/templates/"+id+"/versions/"+name)
}

// loopOccurrenceStatus forwards the occurrence status update. The loop name
// precedes the occurrence id in the path, which breaks forward's fixed
// id-then-name order, hence the dedicated handler.
// mfgraph forwards the MFGraph read surface (artifacts: project tree,
// file list, file content) to the service module proxy. The path
// remainder is the MFGraph backend API path and is opaque to the
// controller; the service-side module proxy applies the MFGraph authz
// end to end, so the controller gate stays team-level project read
// (outer reg) — same shape as the workflow surface.
func (g *Gateway) mfgraph(w http.ResponseWriter, r *http.Request) {
	rest := r.PathValue("rest")
	claims, ok := ClaimsFromContext(r.Context())
	if !ok {
		writeGatewayError(w, http.StatusUnauthorized, "unauthenticated", "missing caller claims")
		return
	}
	// The MFGraph module is project-scoped: every request must carry the
	// project context (X-Atf-Project, set from the claim by the client).
	// The artifacts surface addresses the project in the path
	// (projects/{uid}/tree), so when the caller did not pass an explicit
	// context (?project_uid / X-Atf-Project), derive it from the first path
	// segment. Non-project paths (workspaces/…, snapshots/…) require the
	// caller to pass the context explicitly.
	if claims.ProjectUID == "" {
		segments := strings.Split(rest, "/")
		if len(segments) >= 2 && segments[0] == "projects" && segments[1] != "" {
			claims.ProjectUID = segments[1]
			r = r.WithContext(WithClaims(r.Context(), claims))
		}
	}
	// Module mode (M1.0a): business routes mount directly under the
	// /internal/v1/mfgraph prefix (the prefix replaces the standalone
	// /api/v1 prefix — MFGraph 对接备忘 §1.5 / 05-API 回补), so no
	// /api/v1 sub-path is added.
	internalPath := "/internal/v1/mfgraph"
	if rest != "" {
		internalPath += "/" + rest
	}
	// Module-specific query parameters (file tree / file content / diff /
	// pagination) that the shared taskforge whitelist does not cover.
	extra := url.Values{}
	for _, k := range []string{"path", "base", "cursor"} {
		if v := r.URL.Query()[k]; len(v) > 0 {
			extra[k] = v
		}
	}
	g.proxyWithQuery(w, r, http.MethodGet, internalPath, extra)
}

// mfgraphEvents forwards the MFGraph module event history — the
// artifacts discovery surface. The module has no list endpoints, so the
// workbench reconstructs a project's workspaces + head snapshots from the
// module's outbox events. The service-side handler scopes the query to the
// caller's verified project claim; the limit/before pagination parameters
// are already in the shared taskforge query whitelist.
func (g *Gateway) mfgraphEvents(w http.ResponseWriter, r *http.Request) {
	claims, ok := ClaimsFromContext(r.Context())
	if !ok {
		writeGatewayError(w, http.StatusUnauthorized, "unauthenticated", "missing caller claims")
		return
	}
	if claims.ProjectUID == "" {
		writeGatewayError(w, http.StatusBadRequest, "invalid_request", "project context required (?project_uid)")
		return
	}
	g.proxy(w, r, http.MethodGet, "/internal/v1/modules/mfgraph/events")
}

func (g *Gateway) loopOccurrenceStatus(w http.ResponseWriter, r *http.Request) {
	name, oid := r.PathValue("name"), r.PathValue("oid")
	if !resourceID.MatchString(name) || !resourceID.MatchString(oid) {
		writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid loop name or occurrence id")
		return
	}
	g.proxy(w, r, r.Method, "/internal/v1/loops/"+name+"/occurrences/"+oid+"/status")
}

// family fix: the variable names of the matched route
// pattern (e.g. {id}, {name}, {oid}) are derived from r.Pattern instead of a
// fixed id/name list, so every path variable declared in the external route
// is forwarded positionally into the internal pattern's %s placeholders.
// The previous fixed-name read silently ignored any other variable name
// (e.g. {oid} on /api/v1/occurrences/{oid}), producing a literal
// "%!s(MISSING)" internal path and a permanent service-side 404.
func (g *Gateway) forward(method, pattern string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		vars := patternVars(r.Pattern)
		if !strings.Contains(pattern, "%s") {
			// Path values are not part of the internal path (e.g. the
			// runner-module rollback body carries the module id); still
			// validate them when present.
			for _, name := range vars {
				if v := r.PathValue(name); v != "" && !resourceID.MatchString(v) {
					writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid resource id")
					return
				}
			}
			g.proxy(w, r, method, pattern)
			return
		}
		args := make([]any, 0, 2)
		for _, name := range vars {
			v := r.PathValue(name)
			if !resourceID.MatchString(v) {
				writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid resource id")
				return
			}
			args = append(args, v)
		}
		g.proxy(w, r, method, fmt.Sprintf(pattern, args...))
	}
}

// forwardBody is forward with a compatibility rewrite applied to the caller's
// JSON body before it is proxied. The body is rewritten, never re-signed: the
// caller claims travel in headers and are untouched.
// memoryAnchorID accepts the four unified memory anchor ids. Entry ids are
// ordinary resource ids and are validated by forwardMemoryAnchor separately.
var memoryAnchorID = regexp.MustCompile(`^(agent|human|team|project):[^/?#]+$`)

// forwardMemoryAnchor forwards a memory route whose {anchor} is a unified
// anchor id and whose optional {id} is a platform entry id.
func (g *Gateway) forwardMemoryAnchor(method, pattern string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		anchor := r.PathValue("anchor")
		if !memoryAnchorID.MatchString(anchor) {
			writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid resource id")
			return
		}
		args := []any{anchor}
		if id := r.PathValue("id"); id != "" {
			if !resourceID.MatchString(id) {
				writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid resource id")
				return
			}
			args = append(args, id)
		}
		g.proxy(w, r, method, fmt.Sprintf(pattern, args...))
	}
}

// knowledgeScopeID accepts the four unified knowledge scope ids
// ("agent:<id>", "human:<id>", "team:<id>", "project:<id>"). The generic
// resourceID validator intentionally allows only one path segment without a
// colon, which rejected every KB scope before the request reached the service.
var knowledgeScopeID = regexp.MustCompile(`^(agent|human|team|project):[^/?#]+$`)

// forwardKnowledge forwards a knowledge route whose {scope} variable is a
// unified scope id. Ids are validated with the type prefix and kept opaque.
func (g *Gateway) forwardKnowledge(method, pattern string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope := r.PathValue("scope")
		if !knowledgeScopeID.MatchString(scope) {
			writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid resource id")
			return
		}
		g.proxy(w, r, method, fmt.Sprintf(pattern, scope))
	}
}

func (g *Gateway) forwardBody(method, pattern string, normalize func([]byte) []byte) http.HandlerFunc {
	handler := g.forward(method, pattern)
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
		if err != nil || len(body) > 1<<20 {
			writeGatewayError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 1 MiB")
			return
		}
		body = normalize(body)
		r = r.Clone(r.Context())
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		handler(w, r)
	}
}

// publicSubmitBody adapts the public task-submit body (camelCase, the CLI
// contract: summary/status/report/artifacts) to the TaskForge service
// transition body (result_status/result/report/artifacts). `status` is the
// service result_status. `summary` has no service column, so when `result` is
// absent it is carried as {"summary": <summary>} (result_json) instead of being
// dropped. report and artifacts already share names. The original public
// fields are kept so already-normalized bodies pass through byte-for-byte; the
// service decoder ignores unknown fields.
func publicSubmitBody(body []byte) []byte {
	if len(bytes.TrimSpace(body)) == 0 {
		return body
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return body
	}
	changed := false
	if _, ok := fields["result_status"]; !ok {
		if value, ok := fields["status"]; ok {
			fields["result_status"] = value
			changed = true
		}
	}
	if _, ok := fields["result"]; !ok {
		if value, ok := fields["summary"]; ok {
			if result, err := json.Marshal(map[string]json.RawMessage{"summary": value}); err == nil {
				fields["result"] = result
				changed = true
			}
		}
	}
	if !changed {
		return body
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return encoded
}

// publicTransitionBody adapts the public task-review body (camelCase, the CLI
// contract) to the TaskForge service transition body (snake_case). Both
// spellings are kept when present so an already-normalized body passes through
// byte-for-byte; the service decoder ignores unknown fields. submission_id is
// the accept/reject protocol identity gate; reason is the service field for the
// supporting note. Nothing is invented: an absent submission identity stays
// absent and the service still answers submission_identity_required.
func publicTransitionBody(body []byte) []byte {
	if len(bytes.TrimSpace(body)) == 0 {
		return body
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return body
	}
	changed := false
	for from, to := range map[string]string{"submissionId": "submission_id", "note": "reason"} {
		if _, ok := fields[to]; ok {
			continue
		}
		if value, ok := fields[from]; ok {
			fields[to] = value
			changed = true
		}
	}
	if !changed {
		return body
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return body
	}
	return encoded
}

// patternVars returns the {name} variable names of a Go 1.22+ ServeMux route
// pattern in segment order ("GET /api/v1/x/{id}/y" -> ["id"]).
func patternVars(pattern string) []string {
	var names []string
	for _, seg := range strings.Split(pattern, "/") {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			name := seg[1 : len(seg)-1]
			// Go allows constraints like {id:[0-9]+}; keep the bare name.
			if i := strings.IndexByte(name, ':'); i >= 0 {
				name = name[:i]
			}
			names = append(names, name)
		}
	}
	return names
}

// runnerModules forwards the module version list for the runner module
// named in the path (the service expects ?module=<id>).
func (g *Gateway) runnerModules(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !resourceID.MatchString(name) {
		writeGatewayError(w, http.StatusBadRequest, "invalid_resource_id", "invalid resource name")
		return
	}
	g.proxyWithQuery(w, r, http.MethodGet, "/internal/v1/self/modules", url.Values{"module": {name}})
}

func (g *Gateway) proxy(w http.ResponseWriter, r *http.Request, method, internalPath string) {
	g.proxyWithQuery(w, r, method, internalPath, nil)
}

func (g *Gateway) proxyWithQuery(w http.ResponseWriter, r *http.Request, method, internalPath string, extra url.Values) {
	claims, ok := ClaimsFromContext(r.Context())
	if !ok {
		writeGatewayError(w, http.StatusUnauthorized, "unauthenticated", "missing caller claims")
		return
	}
	if g.Healthy(r.Context(), claims) != nil {
		w.Header().Set("Retry-After", "5")
		writeGatewayError(w, http.StatusServiceUnavailable, "taskforge_unavailable", "task system unavailable")
		return
	}
	query := url.Values{}
	for k, values := range r.URL.Query() {
		if queryWhitelist[k] {
			query[k] = values
		}
	}
	for k, values := range extra {
		query[k] = values
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if err != nil || len(body) > 1<<20 {
		writeGatewayError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 1 MiB")
		return
	}
	headers := http.Header{}
	for _, k := range []string{"Idempotency-Key", "If-Match"} {
		if v := r.Header.Get(k); v != "" {
			headers.Set(k, v)
		}
	}
	resp, err := g.Client.DoWithHeaders(r.Context(), claims, method, internalPath, query, body, headers)
	if err != nil {
		w.Header().Set("Retry-After", "5")
		writeGatewayError(w, http.StatusServiceUnavailable, "taskforge_unavailable", "task system unavailable")
		return
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil || len(raw) > 8<<20 {
		writeGatewayError(w, http.StatusBadGateway, "taskforge_response_too_large", "task system response too large")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	for k, values := range resp.Header {
		if skipForwardHeader(k) {
			continue
		}
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	if resp.StatusCode >= 400 && !json.Valid(raw) {
		writeGatewayError(w, http.StatusBadGateway, "taskforge_bad_gateway", "task system returned an invalid error")
		return
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(raw)
}

func (g *Gateway) Healthy(ctx context.Context, claims Claims) error {
	if g.Health == nil {
		return fmt.Errorf("taskforge: health cache is not configured")
	}
	// Scope the probe to the configured service audience (v1) so it keeps
	// validating when legacy claims are disabled. The actor stays the
	// system/controller identity and TokenJTI is left empty: the client
	// mints it when the claims are v1.
	healthClaims := Claims{ActorType: ActorSystem, ActorID: "controller", Audience: g.Audience, IssuedAt: g.now().Unix()}
	status, err := g.Health.Check(ctx, healthClaims)
	if err != nil {
		return err
	}
	if status.Status != "ok" {
		return fmt.Errorf("taskforge: unhealthy")
	}
	return nil
}

func (g *Gateway) status(w http.ResponseWriter, r *http.Request) {
	healthy := g.Healthy(r.Context(), Claims{}) == nil
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"enabled": true, "healthy": healthy, "version": gatewayVersion(), "protocol": "v1",
		"checked_at": g.now().UTC().Format(time.RFC3339),
	})
}

// gatewayVersion reports the controller build version, or "devel" for an
// unversioned build (go run / test binaries).
func gatewayVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return "devel"
}

func (g *Gateway) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// skipForwardHeader reports whether an upstream response header must not be
// copied to the caller-facing response. Besides the hop-by-hop headers it also
// drops headers that would otherwise apply to the controller origin (cookies,
// redirects, caching, framing and CORS policies): the gateway is a fixed-path
// API surface, not a transparent proxy.
func skipForwardHeader(k string) bool {
	k = http.CanonicalHeaderKey(k)
	// Keys are compared after Go's canonicalisation ("Www-Authenticate",
	// "P3p", "Te"), which is the form net/http stores them in.
	switch k {
	case "Connection", "Keep-Alive", "Transfer-Encoding", "Upgrade", "Trailer", "Te",
		"Content-Length", "Set-Cookie", "Location", "P3p", "Www-Authenticate", "Cache-Control",
		"Content-Security-Policy", "X-Frame-Options",
		// Internal controller-only marker: the service uses it to tell an
		// ACL-hidden 404 from an unimported project. It must never reach a
		// public caller (the body stays identical to a plain not-found).
		"X-Atf-Acl-Hidden":
		return true
	}
	return strings.HasPrefix(k, "Proxy-") || strings.HasPrefix(k, "Access-Control-") ||
		strings.HasPrefix(k, "Cross-Origin-")
}

func writeGatewayError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}})
}
