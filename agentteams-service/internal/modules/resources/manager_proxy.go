package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httputil"
)

// ManagerWriter is the write-through sink of the managers proxy: upsert a
// manager projection from the controller's ManagerResponse, or record a
// deletion tombstone.
type ManagerWriter interface {
	UpsertManagerFromResponse(ctx context.Context, resp ManagerResponse) error
	MarkManagerDeleted(ctx context.Context, name string) error
}

// ManagerProxy forwards manager create/update/delete to the controller and
// mirrors the result into res.managers (R2-5a, A1). The response bytes are
// always the controller's.
type ManagerProxy struct {
	Store         ManagerWriter
	ControllerURL string
	Client        *http.Client
	Log           *slog.Logger
}

// CreateHTTP mounts POST /api/v1/managers.
func (p *ManagerProxy) CreateHTTP() http.Handler { return http.HandlerFunc(p.handleWrite) }

// UpdateHTTP mounts PUT /api/v1/managers/{name}.
func (p *ManagerProxy) UpdateHTTP() http.Handler { return http.HandlerFunc(p.handleWrite) }

// DeleteHTTP mounts DELETE /api/v1/managers/{name}.
func (p *ManagerProxy) DeleteHTTP() http.Handler { return http.HandlerFunc(p.handleDelete) }

func (p *ManagerProxy) handleWrite(w http.ResponseWriter, r *http.Request) {
	up, ok := forwardProxy(w, r, p.ControllerURL, p.Client, p.logger())
	if !ok {
		return
	}
	if up.status >= 200 && up.status <= 299 {
		var resp ManagerResponse
		if err := json.Unmarshal(up.body, &resp); err != nil || resp.Name == "" {
			p.logger().Warn("manager proxy: cannot decode controller response; read path may be stale",
				"status", up.status, "err", err, "request_id", requestID(r))
		} else if err := p.Store.UpsertManagerFromResponse(r.Context(), resp); err != nil {
			p.logger().Warn("manager proxy: write-through failed; read path may be stale",
				"manager", resp.Name, "err", err, "request_id", requestID(r))
		}
	}
	writeUpstream(w, up)
}

func (p *ManagerProxy) handleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidName, "manager name is required")
		return
	}
	up, ok := forwardProxy(w, r, p.ControllerURL, p.Client, p.logger())
	if !ok {
		return
	}
	if up.status == http.StatusNoContent || up.status == http.StatusNotFound {
		if err := p.Store.MarkManagerDeleted(r.Context(), name); err != nil {
			p.logger().Warn("manager proxy: tombstone failed; deleted manager may still list",
				"manager", name, "err", err, "request_id", requestID(r))
		}
	}
	writeUpstream(w, up)
}

func (p *ManagerProxy) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// UpsertManagerFromResponse rebuilds the manager projection from a controller
// ManagerResponse. Fields the response does not carry stay absent until a CR
// import fills them.
func (s *SQLStore) UpsertManagerFromResponse(ctx context.Context, resp ManagerResponse) error {
	if resp.Name == "" {
		return fmt.Errorf("resources: upsert manager: empty name")
	}
	doc := managerDocumentFromResponse(resp)
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("resources: encode manager %q: %w", resp.Name, err)
	}
	if _, err := s.importManager(ctx, raw, s.now()); err != nil {
		return fmt.Errorf("resources: upsert manager %q: %w", resp.Name, err)
	}
	return nil
}

func managerDocumentFromResponse(resp ManagerResponse) managerDocument {
	var doc managerDocument
	doc.Metadata.Name = resp.Name
	doc.Spec.ApprovalMode = resp.ApprovalMode
	doc.Spec.Model = resp.Model
	doc.Spec.ModelProvider = resp.ModelProvider
	doc.Spec.Runtime = resp.Runtime
	doc.Spec.Image = resp.Image
	doc.Spec.Env = resp.Env
	if resp.State != "" {
		state := resp.State
		doc.Spec.State = &state
	}
	doc.Status.Ready = resp.Ready
	doc.Status.Phase = resp.Phase
	doc.Status.MatrixUserID = resp.MatrixUserID
	doc.Status.RoomID = resp.RoomID
	doc.Status.Version = resp.Version
	doc.Status.Message = resp.Message
	doc.Status.WelcomeSent = resp.WelcomeSent
	return doc
}
