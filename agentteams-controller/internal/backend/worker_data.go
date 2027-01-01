package backend

const workerDataPath = "/opt/agent-data"

// Keep package downloads per Worker. Tooling owns its version-specific keys.
// Project-local dependencies, credentials and runtime state stay separate.
func workerCacheEnv(existing map[string]string) map[string]string {
	const cache = workerDataPath + "/cache/"
	defaults := map[string]string{
		"GOMODCACHE":       cache + "go-mod",
		"GOCACHE":          cache + "go-build",
		"NPM_CONFIG_CACHE": cache + "npm",
		"PIP_CACHE_DIR":    cache + "pip",
		"UV_CACHE_DIR":     cache + "uv",
	}
	for key := range existing {
		delete(defaults, key)
	}
	return defaults
}

var workerDataDirs = [...]string{"tools", "cache", "projects"}

const workerDataUID = 10302
