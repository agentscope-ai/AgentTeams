package server

// Route ownership for the public routes that predate the TaskForge gateway.
//
// Gateway configuration (TaskForgeURL + TASKFORGE_CLAIMS_SECRET) only exposes
// the additive TaskForge surface. It never changes the owner of an existing
// public route by itself: the explicit cutover flag AND a constructed gateway
// are both required. This keeps "flag-only" and "gateway-only" combinations on
// the legacy handlers and guarantees every route family always has exactly one
// owner (no 404 gaps, no duplicate registrations that panic the ServeMux).
//
// V1_BACKEND only selects the task-state storage backend; TASK_LIST controls
// only GET /tasks; META/READ/RECOVERY only change handler dispatch. They are
// intentionally not part of the legacy-route ownership decision here.

// taskForgeOwnsLegacyRoutes reports whether the project/task business routes
// (project lifecycle + task detail/writes + task meta writes + loop
// pause/resume) are owned by the TaskForge gateway.
func taskForgeOwnsLegacyRoutes(deps ServerDeps) bool {
	return deps.TaskForgeRoutesCutover && deps.TaskForgeGateway != nil
}

// taskForgeOwnsTaskList reports whether GET /api/v1/tasks is owned by the
// TaskForge gateway. ROUTES_CUTOVER implies the list cutover so the list can
// never stay legacy while task detail/writes move to the service.
func taskForgeOwnsTaskList(deps ServerDeps) bool {
	return (deps.TaskForgeTaskListCutover || deps.TaskForgeRoutesCutover) && deps.TaskForgeGateway != nil
}

// taskForgeOwnsTaskCreate reports whether POST /api/v1/tasks is owned by the
// gateway's bare create forward. The R1 task-state backend always keeps the
// protocol handler as the create owner (provenance/receipt semantics).
func taskForgeOwnsTaskCreate(deps ServerDeps) bool {
	return deps.TaskForgeRoutesCutover && deps.TaskForgeGateway != nil && !deps.TaskStateBackendIsR1
}
