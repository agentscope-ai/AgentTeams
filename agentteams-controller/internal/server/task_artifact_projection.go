package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskblob"
)

var errCombinedSensitiveArtifact = errors.New("final artifact requires explicit download")

func finalArtifactMessageType(mediaType string) string {
	switch strings.SplitN(mediaType, ";", 2)[0] {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/avif":
		return "m.image"
	}
	if strings.HasPrefix(mediaType, "video/") {
		return "m.video"
	}
	return "m.file"
}

// projectTaskArtifact uses the original dispatch Agent's credentials and source
// room. An empty parentEvent projects the report as the attachment's caption.
func (h *CoordinationHandler) projectTaskArtifact(ctx context.Context, e coordinationEvent, file taskFinalArtifact, parentEvent, txn string) (string, error) {
	if h.deps.Provisioner == nil || h.deps.OSS == nil || h.deps.MatrixConfig.ServerURL == "" || !coordinationStorageTeamSafe(e.StorageTeam) || !isSafeTaskID(file.TaskID) || !validTaskFileName(file.Name) || file.Kind != "output" || !validArtifactDigest(file.SHA256) || file.Version != file.SHA256 || file.Size < 0 || file.Size > taskblob.MaxSinglePut {
		return "", fmt.Errorf("final artifact projection unavailable")
	}
	key := path.Join("teams", e.StorageTeam, "shared/tasks", file.TaskID, "artifacts", file.SHA256)
	// Keep chat media bounded independently of task storage capacity.
	if file.Size > taskblob.DefaultMaxBytes {
		if err := verifyBlob(ctx, h.deps.OSS, key, file.Size, file.SHA256); err != nil {
			return "", err
		}
		return h.projectFileReference(ctx, e, file, parentEvent, txn)
	}
	data, err := h.deps.OSS.GetObject(ctx, key)
	sum := sha256.Sum256(data)
	if err != nil || int64(len(data)) != file.Size || hex.EncodeToString(sum[:]) != file.SHA256 {
		return "", fmt.Errorf("final artifact content unavailable or changed")
	}
	mediaType := artifactMediaType(file.Name)
	relation := map[string]any{"rel_type": "com.agentteams.attachment", "event_id": parentEvent}
	room := coordinationString(e.RequesterRoute, "target_session")
	if file.Sensitive || artifactSensitive(file.Name, mediaType, data) {
		file.Sensitive = true
		return h.projectFileReference(ctx, e, file, parentEvent, txn)
	}
	token, err := h.deps.Provisioner.AgentMatrixToken(ctx, e.RecipientKind, e.RecipientName)
	if err != nil {
		return "", err
	}
	target := strings.TrimRight(h.deps.MatrixConfig.ServerURL, "/") + "/_matrix/media/v3/upload?filename=" + url.QueryEscape(path.Base(file.Name))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", mediaType)
	response, err := h.http.Do(req)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusRequestEntityTooLarge {
		return h.projectFileReference(ctx, e, file, parentEvent, txn)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("final artifact media upload rejected")
	}
	var upload struct {
		URI string `json:"content_uri"`
	}
	if json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&upload) != nil || !strings.HasPrefix(upload.URI, "mxc://") {
		return "", fmt.Errorf("final artifact media upload returned no receipt")
	}
	content := map[string]any{"msgtype": "m.file", "body": file.Name, "filename": path.Base(file.Name), "url": upload.URI, "info": map[string]any{"size": file.Size, "mimetype": mediaType},
		"m.relates_to": relation, "org.agentteams.task_artifact": file}
	if parentEvent == "" {
		content["msgtype"], content["body"] = finalArtifactMessageType(mediaType), e.FinalReport
		delete(content, "m.relates_to")
		if user := coordinationString(e.RequesterRoute, "target_user"); strings.HasPrefix(user, "@") {
			content["m.mentions"] = map[string]any{"user_ids": []string{user}}
		}
	}
	return h.sendMatrixContent(ctx, e.RecipientKind, e.RecipientName, room, txn, content, true)
}

func (h *CoordinationHandler) projectFinalReport(ctx context.Context, e coordinationEvent, d *coordinationDelivery, report string, persist func() error) error {
	if d.UserEventID != "" {
		return nil
	}
	if d.ReportSnapshot == "" {
		d.ReportSnapshot = report
		if err := persist(); err != nil {
			return err
		}
	}
	var id string
	var err error
	if len(e.Artifacts) == 1 && !e.Artifacts[0].Sensitive {
		file := e.Artifacts[0]
		e.FinalReport = d.ReportSnapshot
		suffix := "-user-media"
		if finalArtifactMessageType(artifactMediaType(file.Name)) == "m.video" {
			suffix = "-user-video"
		}
		id, err = h.projectArtifact(ctx, e, file, "", e.ID+suffix)
		if err == nil && id != "" {
			d.ArtifactEvents = map[string]string{file.ArtifactID: id}
		} else if !errors.Is(err, errCombinedSensitiveArtifact) {
			return fmt.Errorf("final attachment projection unavailable")
		}
	}
	if id == "" {
		room := coordinationString(e.RequesterRoute, "target_session")
		id, err = h.projectEvent(ctx, e, e.RecipientKind, e.RecipientName, room, e.ID+"-user", d.ReportSnapshot)
		if err != nil || id == "" {
			return fmt.Errorf("final user projection unavailable")
		}
	}
	d.UserEventID = id
	if d.Transport == "matrix" {
		d.MatrixEventID = id
	}
	return persist()
}

func (h *CoordinationHandler) projectFinalArtifacts(ctx context.Context, e coordinationEvent, d *coordinationDelivery, persist func() error) error {
	if len(e.Artifacts) == 0 {
		return nil
	}
	if d.UserEventID == "" {
		return fmt.Errorf("final report must be projected before its artifacts")
	}
	if d.ArtifactEvents == nil {
		d.ArtifactEvents = map[string]string{}
	}
	for _, file := range e.Artifacts {
		if d.ArtifactEvents[file.ArtifactID] != "" {
			continue
		}
		event, err := h.projectArtifact(ctx, e, file, d.UserEventID, e.ID+"-artifact-"+file.ArtifactID)
		if err != nil || event == "" {
			return fmt.Errorf("final artifact projection unavailable")
		}
		d.ArtifactEvents[file.ArtifactID] = event
		// Keep per-file progress even when the next upload exceeds this queue lease.
		if err := persist(); err != nil {
			return err
		}
	}
	return nil
}

// Keep immutable references behind task authorization. The ordinary report
// receipt owns the caption when the attachment must be confirmed separately.
func (h *CoordinationHandler) projectFileReference(ctx context.Context, e coordinationEvent, file taskFinalArtifact, parentEvent, txn string) (string, error) {
	if parentEvent == "" {
		return "", errCombinedSensitiveArtifact
	}
	body := fmt.Sprintf("大文件 %s 请从任务产物下载。", file.Name)
	if file.Sensitive {
		body = fmt.Sprintf("文件 %s 可能含有敏感信息，请在任务产物中确认后查看。", file.Name)
	}
	content := map[string]any{
		"msgtype": "m.notice", "body": body,
		"m.relates_to": map[string]any{"rel_type": "com.agentteams.attachment", "event_id": parentEvent},
		"org.agentteams.task_artifact": struct {
			taskFinalArtifact
			Team          string `json:"team"`
			ReferenceOnly bool   `json:"referenceOnly,omitempty"`
		}{file, e.StorageTeam, !file.Sensitive},
	}
	return h.sendMatrixContent(ctx, e.RecipientKind, e.RecipientName, coordinationString(e.RequesterRoute, "target_session"), txn, content, true)
}
