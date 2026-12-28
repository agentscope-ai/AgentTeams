package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

// Manager attachments live outside the team's output catalog. Only resolve
// them when the original handoff binds this exact task ID to the storage team.
func mainInputPrefix(body []byte, team, id string) string {
	var m struct {
		ID     string `json:"task_id"`
		Kind   string `json:"task_kind"`
		Team   string `json:"team_id"`
		Owner  string `json:"assigned_to"`
		Origin struct {
			Leader string `json:"leader_name"`
			Files  string `json:"source_files"`
			Actor  string `json:"dispatch_agent"`
			Event  string `json:"event_id"`
		} `json:"task_origin"`
	}
	if json.Unmarshal(body, &m) != nil || m.ID != id || m.Kind != "main" || team == "" || m.Team != team || m.Origin.Actor == "" || m.Origin.Event == "" {
		return ""
	}
	// Creation uses the registered resource name, which can differ from the
	// Matrix localpart. Older handoffs only persisted the Matrix identity.
	leader := m.Origin.Leader
	if leader == "" {
		leader, _, _ = strings.Cut(strings.TrimPrefix(m.Owner, "@"), ":")
	}
	if leader == "" || sourceMainTaskID(m.Origin.Actor, team, leader, m.Origin.Event) != id {
		return ""
	}
	if m.Origin.Files != "" {
		if !validArtifactDigest(m.Origin.Files) {
			return ""
		}
		return sourceFilesPrefix("teams/"+team+"/shared/tasks/"+id, m.Origin.Files)
	}
	return "shared/tasks/" + id + "/input/"
}

const mainInputRef = "main-input-"

func (h *ProjectHandler) mainInputFiles(ctx context.Context, prefix string) ([]taskFileResource, error) {
	objects, next, err := h.oss.ListObjectsRecursive(ctx, prefix, "", 65)
	if err != nil || next != "" || len(objects) > 64 {
		return nil, errors.New("cannot enumerate main task attachments")
	}
	var files []taskFileResource
	for _, obj := range objects {
		name := obj.Name
		if strings.HasSuffix(name, "/") {
			continue
		}
		if !validTaskFileName(name) {
			return nil, errors.New("invalid main task attachment")
		}
		meta, err := h.oss.StatMeta(ctx, prefix+name)
		if err != nil || meta.ETag == "" {
			return nil, errors.New("main task attachment unavailable")
		}
		files = append(files, taskFileResource{ArtifactID: mainInputRef + base64.RawURLEncoding.EncodeToString([]byte(name)), Name: name, Kind: "input", Version: httputil.BareETag(meta.ETag), Size: meta.Size, Sensitive: artifactSensitiveName.MatchString(name)})
	}
	return files, nil
}
