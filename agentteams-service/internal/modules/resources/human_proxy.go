package resources

import (
	"context"
	"database/sql"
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

// HumanWriter is the write-through sink of the humans proxy.
type HumanWriter interface {
	UpsertHumanFromResponse(ctx context.Context, resp HumanResponse) error
	MarkHumanDeleted(ctx context.Context, username string) error
}

// HumanProxy forwards human create/update/delete to the controller and mirrors
// the result into the humans projection (R2-5a, A1).
type HumanProxy struct {
	Store         HumanWriter
	ControllerURL string
	Client        *http.Client
	Log           *slog.Logger
}

func (p *HumanProxy) CreateHTTP() http.Handler { return http.HandlerFunc(p.handleWrite) }
func (p *HumanProxy) UpdateHTTP() http.Handler { return http.HandlerFunc(p.handleWrite) }
func (p *HumanProxy) DeleteHTTP() http.Handler { return http.HandlerFunc(p.handleDelete) }

func (p *HumanProxy) handleWrite(w http.ResponseWriter, r *http.Request) {
	up, ok := forwardProxy(w, r, p.ControllerURL, p.Client, p.logger())
	if !ok {
		return
	}
	if up.status >= 200 && up.status <= 299 {
		var resp HumanResponse
		if err := json.Unmarshal(up.body, &resp); err != nil || resp.Name == "" {
			p.logger().Warn("human proxy: cannot decode controller response; read path may be stale",
				"status", up.status, "err", err, "request_id", requestID(r))
		} else if err := p.Store.UpsertHumanFromResponse(r.Context(), resp); err != nil {
			p.logger().Warn("human proxy: write-through failed; read path may be stale",
				"human", resp.Name, "err", err, "request_id", requestID(r))
		}
	}
	writeUpstream(w, up)
}

func (p *HumanProxy) handleDelete(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, httputil.CodeInvalidName, "human name is required")
		return
	}
	up, ok := forwardProxy(w, r, p.ControllerURL, p.Client, p.logger())
	if !ok {
		return
	}
	if up.status == http.StatusNoContent || up.status == http.StatusNotFound {
		if err := p.Store.MarkHumanDeleted(r.Context(), name); err != nil {
			p.logger().Warn("human proxy: tombstone failed; deleted human may still list",
				"human", name, "err", err, "request_id", requestID(r))
		}
	}
	writeUpstream(w, up)
}

// RefreshHuman GETs one human from the controller and upserts the
// projection. A 404 records a tombstone.
func (p *HumanProxy) RefreshHuman(ctx context.Context, name, token string) error {
	status, body, err := p.getController(ctx, "/api/v1/humans/"+name, token)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return p.Store.MarkHumanDeleted(ctx, name)
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("refresh human %q: controller status %d", name, status)
	}
	var resp HumanResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("refresh human %q: decode: %w", name, err)
	}
	if resp.Name == "" {
		return fmt.Errorf("refresh human %q: empty response", name)
	}
	return p.Store.UpsertHumanFromResponse(ctx, resp)
}

// RefreshHumans GETs the controller list and upserts every returned human.
func (p *HumanProxy) RefreshHumans(ctx context.Context, token string) error {
	status, body, err := p.getController(ctx, "/api/v1/humans", token)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("refresh humans: controller status %d", status)
	}
	var list struct {
		Humans []HumanResponse `json:"humans"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return fmt.Errorf("refresh humans: decode: %w", err)
	}
	for _, human := range list.Humans {
		if human.Name == "" {
			continue
		}
		if err := p.Store.UpsertHumanFromResponse(ctx, human); err != nil {
			return err
		}
	}
	return nil
}

func (p *HumanProxy) getController(ctx context.Context, path, token string) (int, []byte, error) {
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

func (p *HumanProxy) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// UpsertHumanFromResponse rebuilds the human projection from a controller
// HumanResponse. Fields not carried by the response (workspace quota/access,
// identitySource) stay absent until a CR import fills them.
func (s *SQLStore) UpsertHumanFromResponse(ctx context.Context, resp HumanResponse) error {
	if resp.Name == "" {
		return fmt.Errorf("resources: upsert human: empty name")
	}
	doc := humanDocumentFromResponse(resp)
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("resources: encode human %q: %w", resp.Name, err)
	}
	if existing, getErr := s.GetHumanByUsername(ctx, resp.Name); getErr == nil && len(existing.Document) > 0 {
		merged, mergeErr := mergeProjectionDocument(existing.Document, raw,
			reflect.TypeOf(doc.Spec), reflect.TypeOf(doc.Status), []string{"labels"}, []string{"username", "managerRooms"})
		if mergeErr != nil {
			return fmt.Errorf("resources: merge human %q: %w", resp.Name, mergeErr)
		}
		// A service-native Human owns spec + metadata. The controller response
		// is only a status refresh; preserve the service row's spec/annotations
		// so a stale read-through cannot undo a native write.
		if existingGen, _ := humanGeneration(existing.Document); existingGen > 0 {
			var mergedMap, existingMap map[string]json.RawMessage
			if err := json.Unmarshal(merged, &mergedMap); err != nil {
				return fmt.Errorf("resources: decode merged human %q: %w", resp.Name, err)
			}
			if err := json.Unmarshal(existing.Document, &existingMap); err != nil {
				return fmt.Errorf("resources: decode existing human %q: %w", resp.Name, err)
			}
			if rawSpec, ok := existingMap["spec"]; ok {
				mergedMap["spec"] = rawSpec
			}
			if meta, ok := existingMap["metadata"]; ok {
				mergedMap["metadata"] = meta
			}
			merged, err = json.Marshal(mergedMap)
			if err != nil {
				return fmt.Errorf("resources: encode merged human %q: %w", resp.Name, err)
			}
		}
		raw = merged
	}
	_, err = s.importHuman(ctx, raw, s.now())
	if err != nil {
		return fmt.Errorf("resources: upsert human %q: %w", resp.Name, err)
	}
	return nil
}

func humanDocumentFromResponse(resp HumanResponse) HumanDocument {
	var doc HumanDocument
	doc.Metadata.Name = resp.Name
	doc.Metadata.Labels = map[string]string{}
	if resp.SystemAdmin {
		doc.Metadata.Labels[SystemAdminLabel] = "true"
	}
	doc.Spec.DisplayName = resp.DisplayName
	doc.Spec.Email = resp.Email
	doc.Spec.PermissionLevel = resp.PermissionLevel
	doc.Spec.AccessibleTeams = resp.AccessibleTeams
	doc.Spec.AccessibleWorkers = resp.AccessibleWorkers
	doc.Spec.Capabilities = resp.Capabilities
	doc.Spec.Note = resp.Note
	doc.Spec.ModelAccess = resp.ModelAccess
	doc.Status.Phase = resp.Phase
	doc.Status.MatrixUserID = resp.MatrixUserID
	doc.Status.InitialPassword = resp.InitialPassword
	doc.Status.Rooms = resp.Rooms
	doc.Status.Message = resp.Message
	return doc
}

// MarkHumanDeleted records the tombstone hiding a controller-deleted human
// from the read path. Unknown usernames are a no-op.
func (s *SQLStore) MarkHumanDeleted(ctx context.Context, username string) error {
	now := s.now()
	return s.withTx(ctx, func(tx *sql.Tx) error {
		var uid string
		err := tx.QueryRowContext(ctx, "SELECT human_uid FROM humans WHERE username = ? FOR UPDATE", username).Scan(&uid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("resources: lock human %q for delete: %w", username, err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO human_deletions (human_uid, deleted_at, reason) VALUES (?, ?, 'controller') "+
				"ON DUPLICATE KEY UPDATE deleted_at = VALUES(deleted_at), reason = VALUES(reason)",
			uid, now); err != nil {
			return fmt.Errorf("resources: tombstone human %q: %w", username, err)
		}
		return nil
	})
}

var _ HumanWriter = (*SQLStore)(nil)
