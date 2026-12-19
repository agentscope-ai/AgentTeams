package server

// Resource projector: the controller → service Human/Manager/Worker/Team CR projection.
//
// Every interval the leader replica lists Team, Human, Manager and Worker CRs
// and POSTs their documents to the service's internal import route, which
// upserts res.teams / res.humans / res.managers / res.workers and the projection tables with the same SQLStore importers the
// offline CLI uses. It is one-way and best-effort: a service outage only logs
// and retries, never blocks or mutates controller state. A content hash of the
// batch skips unchanged CR sets so a quiet cluster does not re-import every
// tick. Only after a successful import (HTTP 2xx and no per-document errors)
// does the hash advance.
//
// Removed CR names are propagated to the service tombstones after a successful
// baseline projection. Stale rows that predate the first projection (or the
// controller's in-memory name set) are not pruned.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
)

const resourceProjectionImportPath = "/internal/v1/resources/import"

// ResourceProjector periodically mirrors Team/Human CRs into the service
// resource projections.
type ResourceProjector struct {
	Reader    client.Reader
	Namespace string
	BaseURL   string
	Token     string
	Interval  time.Duration
	HTTP      *http.Client
	Now       func() time.Time

	lastHash     string
	lastHumans   map[string]bool
	lastManagers map[string]bool
	lastWorkers  map[string]bool
	lastTeams    map[string]bool
}

// NewResourceProjector builds a projector with the same 5s interval and 10s
// request bound as the status pusher.
func NewResourceProjector(reader client.Reader, namespace, baseURL, token string) *ResourceProjector {
	return &ResourceProjector{
		Reader:    reader,
		Namespace: namespace,
		BaseURL:   baseURL,
		Token:     token,
		Interval:  5 * time.Second,
		HTTP:      &http.Client{Timeout: 10 * time.Second},
		Now:       time.Now,
	}
}

// NeedLeaderElection makes the manager run the projector only on the leader
// replica: duplicate imports are idempotent but wasteful.
func (p *ResourceProjector) NeedLeaderElection() bool { return true }

// Start implements manager.Runnable and stops when ctx is cancelled.
func (p *ResourceProjector) Start(ctx context.Context) error {
	if p.Reader == nil || p.BaseURL == "" || p.Token == "" {
		return nil
	}
	interval := p.Interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	log := logf.FromContext(ctx).WithName("resource-projector")
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := p.SyncOnce(ctx); err != nil && ctx.Err() == nil {
			log.Error(err, "resource projection push failed")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

type resourceProjectionBatch struct {
	Humans          []json.RawMessage `json:"humans"`
	Managers        []json.RawMessage `json:"managers"`
	Workers         []json.RawMessage `json:"workers"`
	Teams           []json.RawMessage `json:"teams"`
	DeletedHumans   []string          `json:"deleted_humans,omitempty"`
	DeletedManagers []string          `json:"deleted_managers,omitempty"`
	DeletedWorkers  []string          `json:"deleted_workers,omitempty"`
	DeletedTeams    []string          `json:"deleted_teams,omitempty"`
}

type resourceProjectionReport struct {
	Humans struct {
		Errors []string `json:"errors"`
	} `json:"humans"`
	Managers struct {
		Errors []string `json:"errors"`
	} `json:"managers"`
	Workers struct {
		Errors []string `json:"errors"`
	} `json:"workers"`
	Teams struct {
		Errors []string `json:"errors"`
	} `json:"teams"`
}

// SyncOnce lists and posts one batch. It returns nil without a request when
// the CR set is unchanged since the last successful import.
func (p *ResourceProjector) SyncOnce(ctx context.Context) error {
	if p.Reader == nil || p.BaseURL == "" || p.Token == "" {
		return nil
	}
	var humans v1beta1.HumanList
	if err := p.Reader.List(ctx, &humans, client.InNamespace(p.Namespace)); err != nil {
		return fmt.Errorf("list humans: %w", err)
	}
	var managers v1beta1.ManagerList
	if err := p.Reader.List(ctx, &managers, client.InNamespace(p.Namespace)); err != nil {
		return fmt.Errorf("list managers: %w", err)
	}
	var workers v1beta1.WorkerList
	if err := p.Reader.List(ctx, &workers, client.InNamespace(p.Namespace)); err != nil {
		return fmt.Errorf("list workers: %w", err)
	}
	var teams v1beta1.TeamList
	if err := p.Reader.List(ctx, &teams, client.InNamespace(p.Namespace)); err != nil {
		return fmt.Errorf("list teams: %w", err)
	}
	sort.Slice(humans.Items, func(i, j int) bool { return humans.Items[i].Name < humans.Items[j].Name })
	sort.Slice(managers.Items, func(i, j int) bool { return managers.Items[i].Name < managers.Items[j].Name })
	sort.Slice(workers.Items, func(i, j int) bool { return workers.Items[i].Name < workers.Items[j].Name })
	sort.Slice(teams.Items, func(i, j int) bool { return teams.Items[i].Name < teams.Items[j].Name })

	currentHumans := make(map[string]bool, len(humans.Items))
	for i := range humans.Items {
		currentHumans[humans.Items[i].Name] = true
	}
	currentManagers := make(map[string]bool, len(managers.Items))
	for i := range managers.Items {
		currentManagers[managers.Items[i].Name] = true
	}
	currentWorkers := make(map[string]bool, len(workers.Items))
	for i := range workers.Items {
		currentWorkers[workers.Items[i].Name] = true
	}
	currentTeams := make(map[string]bool, len(teams.Items))
	for i := range teams.Items {
		currentTeams[teams.Items[i].Name] = true
	}
	deletedHumans := absentNames(p.lastHumans, currentHumans)
	deletedManagers := absentNames(p.lastManagers, currentManagers)
	deletedWorkers := absentNames(p.lastWorkers, currentWorkers)
	deletedTeams := absentNames(p.lastTeams, currentTeams)

	batch := resourceProjectionBatch{
		Humans:          make([]json.RawMessage, 0, len(humans.Items)),
		Managers:        make([]json.RawMessage, 0, len(managers.Items)),
		Workers:         make([]json.RawMessage, 0, len(workers.Items)),
		Teams:           make([]json.RawMessage, 0, len(teams.Items)),
		DeletedHumans:   deletedHumans,
		DeletedManagers: deletedManagers,
		DeletedWorkers:  deletedWorkers,
		DeletedTeams:    deletedTeams,
	}
	for i := range humans.Items {
		raw, err := json.Marshal(&humans.Items[i])
		if err != nil {
			return fmt.Errorf("encode human %q: %w", humans.Items[i].Name, err)
		}
		batch.Humans = append(batch.Humans, raw)
	}
	for i := range managers.Items {
		raw, err := json.Marshal(&managers.Items[i])
		if err != nil {
			return fmt.Errorf("encode manager %q: %w", managers.Items[i].Name, err)
		}
		batch.Managers = append(batch.Managers, raw)
	}
	for i := range workers.Items {
		raw, err := json.Marshal(&workers.Items[i])
		if err != nil {
			return fmt.Errorf("encode worker %q: %w", workers.Items[i].Name, err)
		}
		batch.Workers = append(batch.Workers, raw)
	}
	for i := range teams.Items {
		raw, err := json.Marshal(&teams.Items[i])
		if err != nil {
			return fmt.Errorf("encode team %q: %w", teams.Items[i].Name, err)
		}
		batch.Teams = append(batch.Teams, raw)
	}
	payload, err := json.Marshal(batch)
	if err != nil {
		return fmt.Errorf("encode resource projection batch: %w", err)
	}
	sum := sha256.Sum256(payload)
	hash := hex.EncodeToString(sum[:])
	if hash == p.lastHash {
		return nil
	}
	if len(batch.Humans) == 0 && len(batch.Managers) == 0 && len(batch.Workers) == 0 && len(batch.Teams) == 0 &&
		len(batch.DeletedHumans) == 0 && len(batch.DeletedManagers) == 0 && len(batch.DeletedWorkers) == 0 && len(batch.DeletedTeams) == 0 {
		// Nothing to import; remember the empty set so appearing CRs push.
		p.lastHash = hash
		p.lastHumans = currentHumans
		p.lastManagers = currentManagers
		p.lastWorkers = currentWorkers
		p.lastTeams = currentTeams
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		trimTrailingSlash(p.BaseURL)+resourceProjectionImportPath, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build resource projection request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.Token)
	req.Header.Set(internalTimestampHeader, p.now().UTC().Format(time.RFC3339))
	req.Header.Set(internalRequestIDHeader, newPushID())

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("post resource projection: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("resource projection rejected: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read resource projection response: %w", err)
	}
	var report resourceProjectionReport
	if err := json.Unmarshal(body, &report); err != nil {
		return fmt.Errorf("decode resource projection response: %w", err)
	}
	if n := len(report.Humans.Errors) + len(report.Managers.Errors) + len(report.Workers.Errors) + len(report.Teams.Errors); n > 0 {
		// Keep the hash unadvanced so the batch is retried: a per-document
		// error may come from a transient service-side write failure.
		return fmt.Errorf("resource projection reported %d document error(s)", n)
	}
	p.lastHash = hash
	p.lastHumans = currentHumans
	p.lastManagers = currentManagers
	p.lastWorkers = currentWorkers
	p.lastTeams = currentTeams
	return nil
}

// absentNames returns the previous keys that disappeared from current,
// sorted for deterministic payloads. A nil previous set means the controller
// has not completed a first projection yet, so it never invents deletions for
// pre-existing rows.
func absentNames(previous, current map[string]bool) []string {
	if previous == nil {
		return nil
	}
	var out []string
	for name := range previous {
		if !current[name] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (p *ResourceProjector) httpClient() *http.Client {
	if p.HTTP != nil {
		return p.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (p *ResourceProjector) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}
