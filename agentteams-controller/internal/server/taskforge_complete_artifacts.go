package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
)

// A main task never owns artifact rows: the accepted artifacts are registered on
// its completed execution children. `agt task complete <main> --artifact <id>`
// references those accepted artifacts by their public artifact id, which the
// task service cannot resolve against the (empty) main artifact set, so the
// completion was rejected with artifact_invalid. This middleware registers the
// selected accepted artifacts on the completed task before the gateway forwards
// the completion, and rewrites the references to the registered artifact ids.
// Requests without artifacts, and references that do not resolve to an accepted
// child artifact, are forwarded unchanged (the service still rejects them).

const completeArtifactsMaxBody = 1 << 20

// acceptedChildArtifact is one accepted execution-child artifact resolved from
// the controller task records, together with the task-state blob key that backs
// it.
type acceptedChildArtifact struct {
	File    publishedTaskFile
	BlobKey string
}

// discardResponseWriter swallows the error responses of helpers called only to
// resolve a task meta key; the caller acts on the returned error instead.
type discardResponseWriter struct{ header http.Header }

func (d *discardResponseWriter) Header() http.Header {
	if d.header == nil {
		d.header = http.Header{}
	}
	return d.header
}

func (d *discardResponseWriter) Write([]byte) (int, error) { return 0, nil }
func (d *discardResponseWriter) WriteHeader(int)           {}

// completeWithAcceptedArtifacts wraps the gateway's completion handler.
func completeWithAcceptedArtifacts(next http.Handler, project *ProjectHandler, gw *taskforge.Gateway) http.Handler {
	if project == nil || gw == nil || gw.Client == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, completeArtifactsMaxBody+1))
		if err != nil || len(body) > completeArtifactsMaxBody {
			// Let the gateway reject oversized bodies (same limit).
			next.ServeHTTP(w, r)
			return
		}
		restore := func() {
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
		}
		var payload struct {
			Artifacts []string `json:"artifacts"`
		}
		if json.Unmarshal(body, &payload) != nil || len(payload.Artifacts) == 0 {
			restore()
			next.ServeHTTP(w, r)
			return
		}
		claims, ok := taskforge.ClaimsFromContext(r.Context())
		if !ok {
			restore()
			next.ServeHTTP(w, r)
			return
		}
		rewritten, err := rewriteCompletionArtifacts(r, project, gw, claims, r.PathValue("id"), body, payload.Artifacts)
		if err != nil || len(rewritten) == 0 {
			// Best effort: an unresolvable artifact keeps the previous behavior
			// (the service rejects the reference), never a half-registered one.
			restore()
			next.ServeHTTP(w, r)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(rewritten))
		r.ContentLength = int64(len(rewritten))
		next.ServeHTTP(w, r)
	})
}

// rewriteCompletionArtifacts returns the completion body with accepted-artifact
// references replaced by the artifact ids registered on the task. It returns
// (nil, nil) when nothing could be rewritten.
func rewriteCompletionArtifacts(r *http.Request, h *ProjectHandler, gw *taskforge.Gateway, claims taskforge.Claims, id string, body []byte, refs []string) ([]byte, error) {
	accepted, err := h.acceptedChildArtifacts(r, id)
	if err != nil || len(accepted) == 0 {
		return nil, err
	}
	existing := registeredArtifacts(r.Context(), gw, claims, id)
	replacements := map[string]string{}
	for _, ref := range refs {
		if _, seen := replacements[ref]; seen {
			continue
		}
		artifact, ok := accepted[ref]
		if !ok {
			continue
		}
		key := artifact.File.Name + "\x00" + artifact.File.SHA256
		if registered, ok := existing[key]; ok {
			replacements[ref] = registered
			continue
		}
		registered, err := registerCompletionArtifact(r.Context(), gw, claims, id, artifact)
		if err != nil || registered == "" {
			continue
		}
		existing[key] = registered
		replacements[ref] = registered
	}
	if len(replacements) == 0 {
		return nil, nil
	}
	newRefs := make([]string, len(refs))
	changed := false
	for i, ref := range refs {
		if next, ok := replacements[ref]; ok {
			newRefs[i] = next
			changed = true
			continue
		}
		newRefs[i] = ref
	}
	if !changed {
		return nil, nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil || raw == nil {
		return nil, errors.New("completion body is not a JSON object")
	}
	encodedRefs, err := json.Marshal(newRefs)
	if err != nil {
		return nil, err
	}
	raw["artifacts"] = encodedRefs
	return json.Marshal(raw)
}

// acceptedChildArtifacts resolves the accepted artifacts of a main task's
// completed execution children, keyed by public artifact id. It mirrors the
// legacy completion path's evidence resolution and only reads task records.
func (h *ProjectHandler) acceptedChildArtifacts(r *http.Request, id string) (map[string]acceptedChildArtifact, error) {
	if !isSafeTaskID(id) {
		return nil, errors.New("invalid task id")
	}
	probe := &discardResponseWriter{}
	key, _, ok := h.resolveTaskMetaCommitKey(probe, r, id)
	if !ok || key == "" {
		return nil, errors.New("task meta key unavailable")
	}
	body, _, err := h.taskState.ReadTask(r.Context(), key)
	if err != nil {
		return nil, err
	}
	var task map[string]any
	if json.Unmarshal(body, &task) != nil {
		return nil, errors.New("task snapshot unavailable")
	}
	if coordinationString(task, "task_id") != id || coordinationString(task, "task_kind") != "main" {
		return nil, errors.New("completion requires a main task")
	}
	out := map[string]acceptedChildArtifact{}
	nodes, _ := task["tasks"].([]any)
	for _, item := range nodes {
		node, _ := item.(map[string]any)
		childID := coordinationString(node, "task_id")
		if !isSafeTaskID(childID) || coordinationString(node, "status") != "completed" {
			continue
		}
		childKey := path.Join(path.Dir(path.Dir(key)), childID, "meta.json")
		data, _, err := h.taskState.ReadTask(r.Context(), childKey)
		var child map[string]any
		var childRaw map[string]json.RawMessage
		if err != nil || json.Unmarshal(data, &child) != nil || json.Unmarshal(data, &childRaw) != nil {
			continue
		}
		if coordinationString(child, "task_id") != childID || coordinationString(child, "main_task_id") != id {
			continue
		}
		// The accepted files of an execution are its task_files index. Under the
		// R1 backend the reconstructed child document carries no task_submission
		// (the submission lives in the service row), so the index is read
		// directly; the child must be completed, which is the accepted state.
		var index taskFileIndex
		if len(childRaw["task_files"]) == 0 || json.Unmarshal(childRaw["task_files"], &index) != nil {
			continue
		}
		for artifactID, published := range index.Artifacts {
			if published.ArtifactID == "" {
				published.ArtifactID = artifactID
			}
			if published.Name == "" || !validArtifactDigest(published.SHA256) {
				continue
			}
			out[artifactID] = acceptedChildArtifact{
				File:    published,
				BlobKey: path.Dir(childKey) + "/artifacts/" + published.SHA256,
			}
		}
	}
	return out, nil
}

// registeredArtifacts lists the artifacts already registered on the task,
// keyed by name+sha256. Completed-task retries then reuse the existing artifact
// id instead of registering duplicates.
func registeredArtifacts(ctx context.Context, gw *taskforge.Gateway, claims taskforge.Claims, id string) map[string]string {
	out := map[string]string{}
	resp, err := gw.Client.Do(ctx, claims, "GET", "/internal/v1/tasks/"+id+"/artifacts", nil, nil)
	if err != nil || resp == nil {
		return out
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return out
	}
	var listed struct {
		Artifacts []struct {
			ArtifactID string
			Name       string
			Sha256     string
		} `json:"artifacts"`
	}
	if json.Unmarshal(raw, &listed) != nil {
		return out
	}
	for _, artifact := range listed.Artifacts {
		if artifact.ArtifactID == "" {
			continue
		}
		out[artifact.Name+"\x00"+artifact.Sha256] = artifact.ArtifactID
	}
	return out
}

// registerCompletionArtifact registers an accepted child artifact on the
// completed task in the task service and returns the new artifact id.
func registerCompletionArtifact(ctx context.Context, gw *taskforge.Gateway, claims taskforge.Claims, id string, artifact acceptedChildArtifact) (string, error) {
	body, err := json.Marshal(map[string]any{
		"name":       artifact.File.Name,
		"object_key": artifact.BlobKey,
		"sha256":     artifact.File.SHA256,
		"size":       artifact.File.Size,
		"version_id": artifact.File.Version,
		"etag":       artifact.File.SHA256,
	})
	if err != nil {
		return "", err
	}
	resp, err := gw.Client.Do(ctx, claims, "POST", "/internal/v1/tasks/"+id+"/artifacts", nil, body)
	if err != nil || resp == nil {
		if err == nil {
			err = errors.New("artifact registration unavailable")
		}
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", errors.New("artifact registration rejected")
	}
	var ack struct {
		ArtifactID string `json:"artifact_id"`
	}
	if json.Unmarshal(raw, &ack) != nil || ack.ArtifactID == "" {
		return "", errors.New("artifact registration returned no artifact id")
	}
	return ack.ArtifactID, nil
}
