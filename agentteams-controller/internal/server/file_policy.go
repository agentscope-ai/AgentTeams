package server

import (
	"net/http"
	"os"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskblob"
)

// Resolve once per operation. A persisted override can be added here without
// changing the wire contract or pushing environment variables to workers.
func filePolicy() (taskblob.Policy, error) {
	return taskblob.ParsePolicy(os.Getenv("AGENTTEAMS_FILE_MAX_SIZE"))
}

func getFilePolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	policy, err := filePolicy()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, policy)
}
