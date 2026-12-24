package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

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

// RefreshManager GETs one manager from the controller and upserts the
// projection. A 404 records a tombstone.
func (p *ManagerProxy) RefreshManager(ctx context.Context, name, token string) error {
	status, body, err := p.getController(ctx, "/api/v1/managers/"+name, token)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return p.Store.MarkManagerDeleted(ctx, name)
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("refresh manager %q: controller status %d", name, status)
	}
	var resp ManagerResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("refresh manager %q: decode: %w", name, err)
	}
	if resp.Name == "" {
		return fmt.Errorf("refresh manager %q: empty response", name)
	}
	return p.Store.UpsertManagerFromResponse(ctx, resp)
}

// RefreshManagers GETs the controller list and refreshes each manager by
// detail GET. Manager list responses intentionally omit env; going through
// detail keeps the projection's env intact.
func (p *ManagerProxy) RefreshManagers(ctx context.Context, token string) error {
	status, body, err := p.getController(ctx, "/api/v1/managers", token)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("refresh managers: controller status %d", status)
	}
	var list ManagerListResponse
	if err := json.Unmarshal(body, &list); err != nil {
		return fmt.Errorf("refresh managers: decode: %w", err)
	}
	for _, manager := range list.Managers {
		if manager.Name == "" {
			continue
		}
		if err := p.RefreshManager(ctx, manager.Name, token); err != nil {
			return err
		}
	}
	return nil
}

func (p *ManagerProxy) getController(ctx context.Context, path, token string) (int, []byte, error) {
	if p.ControllerURL == "" {
		return 0, nil, errors.New("controller URL is empty")
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.ControllerURL, "/")+path, nil)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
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
	if existing, getErr := s.GetManager(ctx, resp.Name); getErr == nil && len(existing.Document) > 0 {
		merged, mergeErr := mergeProjectionDocument(existing.Document, raw,
			reflect.TypeOf(doc.Spec), reflect.TypeOf(doc.Status), []string{"env"}, nil)
		if mergeErr != nil {
			return fmt.Errorf("resources: merge manager %q: %w", resp.Name, mergeErr)
		}
		// A service-native Manager owns spec + metadata. The controller
		// response is only a status refresh; keep the service row's spec and
		// annotations so a stale read-through cannot revert a native write.
		if existingGen, _ := managerGeneration(existing.Document); existingGen > 0 {
			var mergedMap, existingMap map[string]json.RawMessage
			if err := json.Unmarshal(merged, &mergedMap); err != nil {
				return fmt.Errorf("resources: decode merged manager %q: %w", resp.Name, err)
			}
			if err := json.Unmarshal(existing.Document, &existingMap); err != nil {
				return fmt.Errorf("resources: decode existing manager %q: %w", resp.Name, err)
			}
			if spec, ok := existingMap["spec"]; ok {
				mergedMap["spec"] = spec
			}
			if meta, ok := existingMap["metadata"]; ok {
				mergedMap["metadata"] = meta
			}
			merged, err = json.Marshal(mergedMap)
			if err != nil {
				return fmt.Errorf("resources: encode merged manager %q: %w", resp.Name, err)
			}
		}
		raw = merged
	}
	if _, err := s.importManager(ctx, raw, s.now(), true); err != nil {
		return fmt.Errorf("resources: upsert manager %q: %w", resp.Name, err)
	}
	return nil
}

// mergeJSONDocuments overlays the response-derived document on the existing
// projection while keeping fields the response does not carry. Object values
// merge recursively unless their key is listed in replaceKeys; scalars and
// arrays in the overlay win.
func mergeJSONDocuments(existing, incoming []byte, replaceKeys ...string) ([]byte, error) {
	var base, overlay any
	if err := json.Unmarshal(existing, &base); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(incoming, &overlay); err != nil {
		return nil, err
	}
	replace := make(map[string]bool, len(replaceKeys))
	for _, key := range replaceKeys {
		replace[key] = true
	}
	merged, err := json.Marshal(mergeJSONValue(base, overlay, replace))
	if err != nil {
		return nil, err
	}
	return merged, nil
}

func mergeJSONValue(base, overlay any, replace map[string]bool) any {
	baseMap, baseOK := base.(map[string]any)
	overlayMap, overlayOK := overlay.(map[string]any)
	if !baseOK || !overlayOK {
		return overlay
	}
	for key, value := range overlayMap {
		if replace[key] {
			baseMap[key] = value
			continue
		}
		if current, ok := baseMap[key]; ok {
			baseMap[key] = mergeJSONValue(current, value, replace)
			continue
		}
		baseMap[key] = value
	}
	return baseMap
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
