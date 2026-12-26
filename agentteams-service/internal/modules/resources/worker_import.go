package resources

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// WorkerImportResult reports one Worker CR import batch.
type WorkerImportResult struct {
	Created int
	Updated int
	Skipped int
	Errors  []string
}

// workerDocument is the subset of a controller Worker CR the service stores.
// Fields outside this subset (channels, accessEntries, agentIdentity, …) are
// not in the R1 workers schema and are intentionally ignored.
type workerDocument struct {
	Metadata struct {
		Name        string            `json:"name"`
		UID         string            `json:"uid,omitempty"`
		Annotations map[string]string `json:"annotations,omitempty"`
	} `json:"metadata"`
	Spec struct {
		WorkerName                   string            `json:"workerName,omitempty"`
		Model                        string            `json:"model"`
		ModelProvider                string            `json:"modelProvider,omitempty"`
		SubagentModel                string            `json:"subagentModel,omitempty"`
		LlmStreamFirstContentTimeout string            `json:"llmStreamFirstContentTimeout,omitempty"`
		LlmStreamIdleTimeout         string            `json:"llmStreamIdleTimeout,omitempty"`
		LlmMaxRetries                string            `json:"llmMaxRetries,omitempty"`
		LlmBackoffBase               string            `json:"llmBackoffBase,omitempty"`
		LlmBackoffCap                string            `json:"llmBackoffCap,omitempty"`
		LlmMaxConcurrent             string            `json:"llmMaxConcurrent,omitempty"`
		LlmMaxQpm                    string            `json:"llmMaxQpm,omitempty"`
		LlmRateLimitPause            string            `json:"llmRateLimitPause,omitempty"`
		LlmRateLimitJitter           string            `json:"llmRateLimitJitter,omitempty"`
		LlmAcquireTimeout            string            `json:"llmAcquireTimeout,omitempty"`
		Runtime                      string            `json:"runtime,omitempty"`
		Image                        string            `json:"image,omitempty"`
		Identity                     string            `json:"identity,omitempty"`
		Soul                         string            `json:"soul,omitempty"`
		Agents                       string            `json:"agents,omitempty"`
		Skills                       []string          `json:"skills,omitempty"`
		RemoteSkills                 json.RawMessage   `json:"remoteSkills,omitempty"`
		McpServers                   json.RawMessage   `json:"mcpServers,omitempty"`
		Package                      string            `json:"package,omitempty"`
		Expose                       json.RawMessage   `json:"expose,omitempty"`
		ChannelPolicy                json.RawMessage   `json:"channelPolicy,omitempty"`
		Resources                    json.RawMessage   `json:"resources,omitempty"`
		Env                          map[string]string `json:"env,omitempty"`
		ApprovalMode                 string            `json:"approvalMode,omitempty"`
		LlmHeartbeatEnabled          *bool             `json:"llmHeartbeatEnabled,omitempty"`
		IdleTimeout                  string            `json:"idleTimeout,omitempty"`
		ContainerManaged             *bool             `json:"containerManaged,omitempty"`
		State                        *string           `json:"state,omitempty"`
	} `json:"spec"`
	Status struct {
		Phase            string `json:"phase,omitempty"`
		MatrixUserID     string `json:"matrixUserID,omitempty"`
		RoomID           string `json:"roomID,omitempty"`
		ContainerState   string `json:"containerState,omitempty"`
		Message          string `json:"message,omitempty"`
		LastActiveAt     string `json:"lastActiveAt,omitempty"`
		AgentStatus      string `json:"agentStatus,omitempty"`
		RunningTaskCount *int   `json:"runningTaskCount,omitempty"`
		LastRunAt        string `json:"lastRunAt,omitempty"`
		LastFinishAt     string `json:"lastFinishAt,omitempty"`
	} `json:"status"`
}

// ImportWorkers upserts controller Worker CRs into res.workers. It never
// enqueues an outbox event: the controller already runs these workers, and
// the import is a migration step (28 号五步). Existing rows are skipped
// unless force is set; force updates spec/observed state in place while
// preserving generation/created_at so status callbacks stay valid.
func (s *SQLStore) ImportWorkers(ctx context.Context, docs []json.RawMessage, force bool) (WorkerImportResult, error) {
	return s.importWorkers(ctx, docs, force, false)
}

// ImportWorkersForProjection is the controller-projection importer: it forces
// updates and, unlike the offline importer, revives a soft-deleted row when the
// controller re-creates a Worker with the same name.
func (s *SQLStore) ImportWorkersForProjection(ctx context.Context, docs []json.RawMessage) (WorkerImportResult, error) {
	return s.importWorkers(ctx, docs, true, true)
}

func (s *SQLStore) importWorkers(ctx context.Context, docs []json.RawMessage, force, restoreDeleted bool) (WorkerImportResult, error) {
	var result WorkerImportResult
	now := s.now()
	for i, raw := range docs {
		outcome, err := s.importWorker(ctx, raw, force, restoreDeleted, now)
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("item %d: %v", i, err))
			continue
		}
		switch outcome {
		case workerImportCreated:
			result.Created++
		case workerImportUpdated:
			result.Updated++
		default:
			result.Skipped++
		}
	}
	return result, nil
}

// MarkWorkerDeleted hides a controller-deleted Worker from the service read
// path. Unknown Workers are a no-op, matching the Human/Team tombstones.
func (s *SQLStore) MarkWorkerDeleted(ctx context.Context, name string) error {
	now := s.now()
	if _, err := s.DB.ExecContext(ctx,
		"UPDATE workers SET deleted_at = ?, version = version + 1, updated_at = ? WHERE name = ? AND deleted_at IS NULL",
		now, now, name); err != nil {
		return fmt.Errorf("resources: mark worker %q deleted: %w", name, err)
	}
	return nil
}

type workerImportOutcome int

const (
	workerImportSkipped workerImportOutcome = iota
	workerImportCreated
	workerImportUpdated
)

// WorkerIDAnnotation optionally pins worker_uid (identity model §2.1,
// R4b grants G1 / B+); the service generates one at first import when
// absent, mirroring human_uid / team_uid.
const WorkerIDAnnotation = "agentteams.io/worker-id"

func (s *SQLStore) importWorker(ctx context.Context, raw json.RawMessage, force, restoreDeleted bool, now time.Time) (workerImportOutcome, error) {
	var doc workerDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, fmt.Errorf("decode worker: %w", err)
	}
	name := strings.TrimSpace(doc.Metadata.Name)
	if name == "" {
		return 0, errors.New("worker metadata.name is required")
	}
	worker, err := workerFromDocument(name, &doc, now)
	if err != nil {
		return 0, err
	}
	annotatedUID := strings.TrimSpace(doc.Metadata.Annotations[WorkerIDAnnotation])
	if annotatedUID != "" && !ValidTeamUID(annotatedUID) {
		return 0, fmt.Errorf("annotation %s=%q is not a 26-char ULID", WorkerIDAnnotation, annotatedUID)
	}
	if annotatedUID == "" {
		if uid, gerr := NewTeamUID(); gerr == nil {
			worker.WorkerUID = uid
		}
	} else {
		worker.WorkerUID = annotatedUID
	}

	var outcome workerImportOutcome
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var (
			generation int64
			version    int64
			deleted    sql.NullTime
			storedUID  sql.NullString
		)
		lerr := tx.QueryRowContext(ctx,
			"SELECT generation, version, deleted_at, worker_uid FROM workers WHERE name = ? FOR UPDATE", name).
			Scan(&generation, &version, &deleted, &storedUID)
		switch {
		case lerr == nil:
			if !force || (deleted.Valid && !restoreDeleted) {
				outcome = workerImportSkipped
				return nil
			}
			if generation > 1 {
				incomingGen := int64(0)
				if rawGen := strings.TrimSpace(doc.Metadata.Annotations[managerProvisionGenerationAnnotation]); rawGen != "" {
					incomingGen, _ = strconv.ParseInt(rawGen, 10, 64)
				}
				if incomingGen < generation {
					outcome = workerImportSkipped
					return nil
				}
			}
			specArgs, aerr := workerSpecArgs(worker.Spec())
			if aerr != nil {
				return fmt.Errorf("worker %q: %w", name, aerr)
			}
			args := make([]any, 0, len(specArgs)+16)
			args = append(args, specArgs...)
			args = append(args,
				worker.SpecHash,
				nullableString(worker.ObservedPhase),
				nullableString(worker.ObservedContainerState),
				nullableString(worker.MatrixUserID),
				nullableString(worker.RoomID),
				nullableString(worker.Message),
				nullableTime(worker.LastActiveAt),
				nullableString(worker.AgentStatus),
				nullableInt(worker.RunningTaskCount),
				nullableTime(worker.LastRunAt),
				nullableTime(worker.LastFinishAt),
				now,
				name,
			)
			updateSQL := importWorkerUpdateSQL
			if deleted.Valid {
				updateSQL = importWorkerRestoreUpdateSQL
			}
			if _, err := tx.ExecContext(ctx, updateSQL, args...); err != nil {
				return fmt.Errorf("update worker %q: %w", name, err)
			}
			// worker_uid is issued once (B+); backfill legacy rows on the
			// next import. A pinned annotation conflicting with a stored
			// UID is an error, never a silent overwrite.
			if storedUID.Valid && storedUID.String != "" {
				if annotatedUID != "" && annotatedUID != storedUID.String {
					return fmt.Errorf("annotation %s=%q conflicts with stored worker_uid %q", WorkerIDAnnotation, annotatedUID, storedUID.String)
				}
			} else if worker.WorkerUID != "" {
				if _, err := tx.ExecContext(ctx, "UPDATE workers SET worker_uid = ? WHERE name = ? AND worker_uid IS NULL", worker.WorkerUID, name); err != nil {
					return fmt.Errorf("backfill worker_uid for %q: %w", name, err)
				}
			}
			outcome = workerImportUpdated
			return nil
		case errors.Is(lerr, sql.ErrNoRows):
			args, aerr := insertWorkerArgs(worker)
			if aerr != nil {
				return fmt.Errorf("worker %q: %w", name, aerr)
			}
			if _, err := tx.ExecContext(ctx, workerInsertSQL, args...); err != nil {
				if isDuplicateKey(err) {
					outcome = workerImportSkipped
					return nil
				}
				return fmt.Errorf("insert worker %q: %w", name, err)
			}
			outcome = workerImportCreated
			return nil
		default:
			return fmt.Errorf("lock worker %q: %w", name, lerr)
		}
	})
	if err != nil {
		return 0, err
	}
	return outcome, nil
}

func workerFromDocument(name string, doc *workerDocument, now time.Time) (*Worker, error) {
	containerManaged := true
	if doc.Spec.ContainerManaged != nil {
		containerManaged = *doc.Spec.ContainerManaged
	}
	state := ""
	if doc.Spec.State != nil {
		state = *doc.Spec.State
	}
	worker := &Worker{
		Name:                         name,
		WorkerName:                   doc.Spec.WorkerName,
		Model:                        doc.Spec.Model,
		ModelProvider:                doc.Spec.ModelProvider,
		SubagentModel:                doc.Spec.SubagentModel,
		LLMStreamFirstContentTimeout: doc.Spec.LlmStreamFirstContentTimeout,
		LLMStreamIdleTimeout:         doc.Spec.LlmStreamIdleTimeout,
		LLMMaxRetries:                doc.Spec.LlmMaxRetries,
		LLMBackoffBase:               doc.Spec.LlmBackoffBase,
		LLMBackoffCap:                doc.Spec.LlmBackoffCap,
		LLMMaxConcurrent:             doc.Spec.LlmMaxConcurrent,
		LLMMaxQPM:                    doc.Spec.LlmMaxQpm,
		LLMRateLimitPause:            doc.Spec.LlmRateLimitPause,
		LLMRateLimitJitter:           doc.Spec.LlmRateLimitJitter,
		LLMAcquireTimeout:            doc.Spec.LlmAcquireTimeout,
		Runtime:                      doc.Spec.Runtime,
		Image:                        doc.Spec.Image,
		Identity:                     doc.Spec.Identity,
		Soul:                         doc.Spec.Soul,
		Agents:                       doc.Spec.Agents,
		Skills:                       doc.Spec.Skills,
		RemoteSkills:                 doc.Spec.RemoteSkills,
		MCPServers:                   doc.Spec.McpServers,
		PackageRef:                   doc.Spec.Package,
		Expose:                       doc.Spec.Expose,
		ChannelPolicy:                doc.Spec.ChannelPolicy,
		Resources:                    doc.Spec.Resources,
		Env:                          doc.Spec.Env,
		ContainerManaged:             containerManaged,
		DesiredState:                 state,
		ApprovalMode:                 doc.Spec.ApprovalMode,
		LlmHeartbeatEnabled:          doc.Spec.LlmHeartbeatEnabled,
		IdleTimeout:                  doc.Spec.IdleTimeout,
		ObservedPhase:                doc.Status.Phase,
		ObservedContainerState:       doc.Status.ContainerState,
		MatrixUserID:                 doc.Status.MatrixUserID,
		RoomID:                       doc.Status.RoomID,
		Message:                      doc.Status.Message,
		AgentStatus:                  doc.Status.AgentStatus,
		RunningTaskCount:             doc.Status.RunningTaskCount,
		CreatedAt:                    now,
		UpdatedAt:                    now,
	}
	if worker.ObservedPhase == "" {
		worker.ObservedPhase = "Pending"
	}
	if worker.Runtime == "" {
		worker.Runtime = runtimeOpenClaw
	}
	worker.LastActiveAt = parseImportTime(doc.Status.LastActiveAt)
	worker.LastRunAt = parseImportTime(doc.Status.LastRunAt)
	worker.LastFinishAt = parseImportTime(doc.Status.LastFinishAt)
	worker.Generation = 1
	worker.Version = 1
	spec := worker.Spec()
	hash, err := SpecHash(spec)
	if err != nil {
		return nil, fmt.Errorf("worker %q spec hash: %w", name, err)
	}
	worker.SpecHash = hash
	return worker, nil
}

// Document renders the worker row as a CR-shaped document for the
// internal read face (R3-2 P5). It is the reverse of workerFromDocument
// over the stored subset: fields res.workers does not persist
// (channels, accessEntries, agentIdentity, volumes, mounts, …) stay
// absent, matching the stored-schema limitation recorded in the
// R3-2 plan §4.2. Callers decode the document into the controller
// Worker type.
func (w *Worker) Document() ([]byte, error) {
	var doc workerDocument
	doc.Metadata.Name = w.Name
	if w.WorkerUID != "" {
		doc.Metadata.Annotations = map[string]string{WorkerIDAnnotation: w.WorkerUID}
	}
	spec := &doc.Spec
	spec.WorkerName = w.WorkerName
	spec.Model = w.Model
	spec.ModelProvider = w.ModelProvider
	spec.SubagentModel = w.SubagentModel
	spec.LlmStreamFirstContentTimeout = w.LLMStreamFirstContentTimeout
	spec.LlmStreamIdleTimeout = w.LLMStreamIdleTimeout
	spec.LlmMaxRetries = w.LLMMaxRetries
	spec.LlmBackoffBase = w.LLMBackoffBase
	spec.LlmBackoffCap = w.LLMBackoffCap
	spec.LlmMaxConcurrent = w.LLMMaxConcurrent
	spec.LlmMaxQpm = w.LLMMaxQPM
	spec.LlmRateLimitPause = w.LLMRateLimitPause
	spec.LlmRateLimitJitter = w.LLMRateLimitJitter
	spec.LlmAcquireTimeout = w.LLMAcquireTimeout
	spec.Runtime = w.Runtime
	spec.Image = w.Image
	spec.Identity = w.Identity
	spec.Soul = w.Soul
	spec.Agents = w.Agents
	spec.Skills = w.Skills
	spec.RemoteSkills = w.RemoteSkills
	spec.McpServers = w.MCPServers
	spec.Package = w.PackageRef
	spec.Expose = w.Expose
	spec.ChannelPolicy = w.ChannelPolicy
	spec.Resources = w.Resources
	spec.Env = w.Env
	spec.ApprovalMode = w.ApprovalMode
	spec.LlmHeartbeatEnabled = w.LlmHeartbeatEnabled
	spec.IdleTimeout = w.IdleTimeout
	spec.ContainerManaged = &w.ContainerManaged
	if w.DesiredState != "" {
		state := w.DesiredState
		spec.State = &state
	}
	st := &doc.Status
	st.Phase = w.ObservedPhase
	st.ContainerState = w.ObservedContainerState
	st.MatrixUserID = w.MatrixUserID
	st.RoomID = w.RoomID
	st.Message = w.Message
	st.AgentStatus = w.AgentStatus
	st.RunningTaskCount = w.RunningTaskCount
	if w.LastActiveAt != nil {
		st.LastActiveAt = w.LastActiveAt.UTC().Format(time.RFC3339Nano)
	}
	if w.LastRunAt != nil {
		st.LastRunAt = w.LastRunAt.UTC().Format(time.RFC3339Nano)
	}
	if w.LastFinishAt != nil {
		st.LastFinishAt = w.LastFinishAt.UTC().Format(time.RFC3339Nano)
	}
	// Wrap with apiVersion/kind so the document decodes as a Worker CR.
	type envelope struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   any    `json:"metadata"`
		Spec       any    `json:"spec"`
		Status     any    `json:"status,omitempty"`
	}
	return json.Marshal(envelope{
		APIVersion: "agentteams.io/v1beta1",
		Kind:       "Worker",
		Metadata:   doc.Metadata,
		Spec:       doc.Spec,
		Status:     doc.Status,
	})
}

func parseImportTime(raw string) *time.Time {
	if raw == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil
	}
	return &t
}

// importWorkerUpdateSQL rewrites spec + observed state in place, bumping
// version but keeping generation/created_at (no outbox event).
var importWorkerUpdateSQL = "UPDATE workers SET " + workerSpecAssignments +
	", spec_hash = ?, observed_phase = ?, observed_container_state = ?, matrix_user_id = ?, room_id = ?, " +
	"message = ?, last_active_at = ?, agent_status = ?, running_task_count = ?, last_run_at = ?, last_finish_at = ?, " +
	"version = version + 1, updated_at = ? WHERE name = ? AND deleted_at IS NULL"

var importWorkerRestoreUpdateSQL = "UPDATE workers SET " + workerSpecAssignments +
	", spec_hash = ?, observed_phase = ?, observed_container_state = ?, matrix_user_id = ?, room_id = ?, " +
	"message = ?, last_active_at = ?, agent_status = ?, running_task_count = ?, last_run_at = ?, last_finish_at = ?, " +
	"deleted_at = NULL, version = version + 1, updated_at = ? WHERE name = ?"
