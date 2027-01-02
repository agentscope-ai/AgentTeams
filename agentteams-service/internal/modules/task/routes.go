package task

// Route is one internal HTTP route declared by the task module.
type Route struct {
	Method  string
	Pattern string
}

// Routes is the static side of the catalog<->mux drift gate: the operation
// catalog (internal/kernel/operations) must map every operation onto one of
// these routes, and every route here must be either catalogued or listed as an
// explicit test exemption. Keep it in lockstep with RegisterAt.
var Routes = []Route{
	{Method: "GET", Pattern: "/internal/v1/approvals"},
	{Method: "GET", Pattern: "/internal/v1/approvals/{id}"},
	{Method: "POST", Pattern: "/internal/v1/approvals/{id}"},
	{Method: "POST", Pattern: "/internal/v1/approvals/{id}/decide"},
	{Method: "GET", Pattern: "/internal/v1/events"},
	{Method: "POST", Pattern: "/internal/v1/events"},
	{Method: "GET", Pattern: "/internal/v1/healthz"},
	{Method: "GET", Pattern: "/internal/v1/imports"},
	{Method: "GET", Pattern: "/internal/v1/imports/{id}"},
	{Method: "GET", Pattern: "/internal/v1/imports/{id}/conflicts"},
	{Method: "POST", Pattern: "/internal/v1/imports/legacy"},
	{Method: "POST", Pattern: "/internal/v1/imports/{id}/rollback"},
	{Method: "GET", Pattern: "/internal/v1/loops"},
	{Method: "POST", Pattern: "/internal/v1/loops"},
	{Method: "GET", Pattern: "/internal/v1/loops/{name}"},
	{Method: "POST", Pattern: "/internal/v1/loops/{id}/pause"},
	{Method: "POST", Pattern: "/internal/v1/loops/{id}/resume"},
	{Method: "POST", Pattern: "/internal/v1/loops/{id}/trigger"},
	{Method: "GET", Pattern: "/internal/v1/loops/{id}/occurrences"},
	{Method: "POST", Pattern: "/internal/v1/loops/{id}/occurrences/{oid}/status"},
	{Method: "GET", Pattern: "/internal/v1/loops/{id}/iterations"},
	{Method: "GET", Pattern: "/internal/v1/occurrences/{id}"},
	{Method: "GET", Pattern: "/internal/v1/projects"},
	{Method: "POST", Pattern: "/internal/v1/projects"},
	{Method: "GET", Pattern: "/internal/v1/projects/{uid}"},
	// L1: service-side room bindings of one project (uid or key addressed).
	{Method: "GET", Pattern: "/internal/v1/projects/{uid}/rooms"},
	{Method: "GET", Pattern: "/internal/v1/projects/{uid}/nodes"},
	{Method: "POST", Pattern: "/internal/v1/projects/{uid}/nodes"},
	{Method: "DELETE", Pattern: "/internal/v1/projects/{uid}/nodes/{nodeId}"},
	// SPEC-PROJECT-UID-CA v2 (C-side): the write API for the
	// res.project_rooms bindings (room_id strict; an already-bound room
	// answers 409, never last-wins).
	{Method: "PUT", Pattern: "/internal/v1/projects/{uid}/rooms"},
	// Unbind one room from the project (idempotent 404 when not bound).
	{Method: "DELETE", Pattern: "/internal/v1/projects/{uid}/rooms/{roomId}"},
	{Method: "GET", Pattern: "/internal/v1/projects/{uid}/events"},
	// C① new feature: project lifecycle history (service-plane snapshots).
	{Method: "GET", Pattern: "/internal/v1/projects/{uid}/history"},
	// generic CAS commit of the project meta document.
	{Method: "PUT", Pattern: "/internal/v1/projects/{uid}/meta"},
	{Method: "POST", Pattern: "/internal/v1/projects/{uid}/pause"},
	{Method: "POST", Pattern: "/internal/v1/projects/{uid}/resume"},
	{Method: "POST", Pattern: "/internal/v1/projects/{uid}/complete"},
	{Method: "POST", Pattern: "/internal/v1/projects/{uid}/replan"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/progress"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/checklist"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/checklist"},
	{Method: "POST", Pattern: "/internal/v1/projects/{uid}/cancel"},
	{Method: "GET", Pattern: "/internal/v1/projects/{uid}/acl"},
	{Method: "PUT", Pattern: "/internal/v1/projects/{uid}/acl"},
	{Method: "POST", Pattern: "/internal/v1/projects/{uid}/acl"},
	{Method: "PATCH", Pattern: "/internal/v1/projects/{uid}/acl/{principal_type}/{principal_uid}"},
	{Method: "DELETE", Pattern: "/internal/v1/projects/{uid}/acl/{principal_type}/{principal_uid}"},
	{Method: "POST", Pattern: "/internal/v1/projects/{uid}/acl/transfer-owner"},
	{Method: "POST", Pattern: "/internal/v1/projects/{uid}/acl/leave"},
	{Method: "GET", Pattern: "/internal/v1/tasks"},
	{Method: "POST", Pattern: "/internal/v1/tasks"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}"},
	// generic CAS commit of the task meta document.
	{Method: "PUT", Pattern: "/internal/v1/tasks/{id}/meta"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/claim"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/reassign"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/renew"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/attention"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/attention"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/attention/resolve"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/reviews"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/reviews"},
	{Method: "PUT", Pattern: "/internal/v1/tasks/{id}/review-gate"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/review-gate/start"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/review-gate/votes"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/review-gate/decide"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/review-gate"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/timeline"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/checkpoints"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/checkpoints"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/checkpoints/{cid}"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/checkpoints/{cid}"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/reopen"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/artifacts"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/artifacts"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/approvals"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/unblock"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/{action}"},
	// Persist (upstream #2095).
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/persist"},
	{Method: "GET", Pattern: "/internal/v1/tasks/persist/active"},
	// task/v1 aliases.
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/plan"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/begin"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/amend"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/rework"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/force_finish"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/files"},
	{Method: "GET", Pattern: "/internal/v1/tasks/{id}/files/{artifact_id}"},
	{Method: "POST", Pattern: "/internal/v1/tasks/{id}/files"},
	{Method: "GET", Pattern: "/internal/v1/workflows/templates"},
	{Method: "POST", Pattern: "/internal/v1/workflows/templates"},
	{Method: "GET", Pattern: "/internal/v1/workflows/templates/{tid}/versions/{v}"},
	{Method: "POST", Pattern: "/internal/v1/workflows/templates/{tid}/publish"},
	{Method: "POST", Pattern: "/internal/v1/workflows/{uid}/instantiate"},
	{Method: "POST", Pattern: "/internal/v1/workflows/{uid}/upgrade-template"},
	{Method: "GET", Pattern: "/internal/v1/workflows/{uid}/workstreams"},
	{Method: "GET", Pattern: "/internal/v1/workflows/{uid}/workstreams/{team}"},
	{Method: "GET", Pattern: "/internal/v1/workstreams/{uid}/{team}/events"},
	{Method: "GET", Pattern: "/internal/v1/workflows/{uid}"},
	{Method: "GET", Pattern: "/internal/v1/workflows/{uid}/events"},
	{Method: "POST", Pattern: "/internal/v1/workflows/{uid}/sync"},
	{Method: "POST", Pattern: "/internal/v1/workflows/{uid}/approvals"},
	{Method: "GET", Pattern: "/internal/v1/workflows/{uid}/approvals"},
	{Method: "POST", Pattern: "/internal/v1/workflows/{uid}/checkpoints"},
	{Method: "GET", Pattern: "/internal/v1/workflows/{uid}/checkpoints"},
}

// InternalRoutes are controller-facing routes mounted directly on the service
// with httpapi.InternalAuth, outside Handler.RegisterAt (the claims-guarded
// module internal mux).
var InternalRoutes = []Route{
	{Method: "GET", Pattern: ProjectRoomInvitesPath},
}
