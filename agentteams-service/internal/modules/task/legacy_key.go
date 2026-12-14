package task

// projectKeyMaxRunes bounds projects.project_key (VARCHAR(128), widened by
// migration 0039 because the real legacy corpus has project ids up to 70
// chars). Legacy titles used as a fallback key can be longer, so clamp them
// rune-safely instead of failing the whole import batch.
const projectKeyMaxRunes = 128

func clampProjectKey(key string) string {
	r := []rune(key)
	if len(r) <= projectKeyMaxRunes {
		return key
	}
	return string(r[:projectKeyMaxRunes])
}

// legacyProjectKey resolves the project key of one legacy image, preferring
// project_id (task/v1 design), then the camelCase projectId spelling the
// 2026-07 corpus slice uses, and finally title for task-only images without
// either id (F-C: camelCase metas must key off projectId, not title).
func legacyProjectKey(legacy map[string]any) string {
	key := metaString(legacy, "project_id")
	if key == "" {
		key = metaString(legacy, "projectId")
	}
	if key == "" {
		key = metaString(legacy, "title")
	}
	return clampProjectKey(key)
}

// legacyOwnerScope derives the ownership tuple of one legacy image from its
// meta (F-A single source, mirrored from the tasks phase): a team field
// (team_id preferred, then the short team spelling) scopes the project to
// that team; otherwise the project is global. Both import phases (workflow
// and tasks) must use this helper so one import never writes two rows with
// contradictory scopes for the same key.
func legacyOwnerScope(legacy map[string]any) (scope, teamID string) {
	team := metaString(legacy, "team_id")
	if team == "" {
		team = metaString(legacy, "team")
	}
	if team != "" {
		return "team", team
	}
	return "global", ""
}
