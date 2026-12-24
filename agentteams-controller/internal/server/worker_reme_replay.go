package server

// ReMe replay injection (design 1412-02 §5 + doc 10 §5.3): at DSH worker
// creation time, wire the worker to its platform-side ReMe agent endpoint
// so every container (re)creation replays the wiring automatically.
//
// Mechanism: the DSH worker entrypoint copies
// agents/<name>/runtime/dsh/profile-patch.yml from shared storage into
// DSH_HOME/profiles/headless/cordis.patch.yml on every container start, and
// the DSH loader consumes that file at process start. So the controller
// merges the reme-memory loader entry into that durable OSS object BEFORE
// the container is created; no exec into a running container is needed and
// every future recreation re-hydrates from the same object. This replaces
// the manual PUT /api/v1/workers/{name}/dsh-plugins/config replay (the
// "不重放" gap found in item 2047) with a built-in creation step.
//
// Strictly best-effort: a ReMe/service outage must never block worker
// creation. Every failure is returned so the caller can log it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"time"

	"gopkg.in/yaml.v3"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// ReMeAgentView is the JSON projection of one reme_agent_config row as
// returned by the service internal face.
type ReMeAgentView struct {
	AgentID   string `json:"agent_id"`
	Endpoint  string `json:"endpoint"`  // path form: /internal/v1/reme/<agentID>
	AuthToken string `json:"authToken"` // per-agent REME_API_TOKEN
	Status    string `json:"status"`    // provisioned | running | stopped | reclaimed | degraded
	Version   int64  `json:"version"`
}

// ReMeReplayer wires newly created DSH workers to their platform ReMe agent
// endpoint via the durable profile-patch object. Nil/disabled when the
// deployment has no service URL + internal token + object store.
type ReMeReplayer struct {
	ServiceBaseURL string
	Token          string
	OSS            oss.StorageClient
	HTTP           *http.Client
	// AutoProvision creates the service-side agent row for a worker that has
	// none yet (AGENTTEAMS_CONTROLLER_REME_AUTO_PROVISION, default false:
	// only agents explicitly declared "this agent uses central ReMe" get
	// provisioned).
	AutoProvision bool
	Logf          func(format string, args ...any)
}

// NewReMeReplayer builds the replayer; logf may be nil (discards).
func NewReMeReplayer(baseURL, token string, store oss.StorageClient, autoProvision bool, logf func(string, ...any)) *ReMeReplayer {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &ReMeReplayer{
		ServiceBaseURL: trimTrailingSlash(baseURL),
		Token:          token,
		OSS:            store,
		HTTP:           &http.Client{Timeout: 15 * time.Second},
		AutoProvision:  autoProvision,
		Logf:           logf,
	}
}

func (r *ReMeReplayer) enabled() bool {
	return r != nil && r.ServiceBaseURL != "" && r.Token != "" && r.OSS != nil
}

// ReMeWiring is the per-agent ReMe connection resolved for a worker: the
// worker-visible service-proxy endpoint (absolute URL base) and the per-agent
// REME_API_TOKEN. The runtime-specific channel applies it (DSH: merged here
// into the durable profile patch; Pi: the caller puts it on the Worker's
// mcp.servers entry, from which the controller renders runtime.yaml).
type ReMeWiring struct {
	Endpoint  string
	AuthToken string
}

// EnsureWiring wires workerName to its platform ReMe agent endpoint when the
// agent exists (or is provisioned under AutoProvision). Best-effort: the
// caller logs the returned error and proceeds with worker creation.
//
// DSH workers get the durable profile-patch entry merged here. Pi workers
// return the wiring for the caller to apply to the Worker spec (mcp.servers);
// other runtimes are out of scope and return nil.
func (r *ReMeReplayer) EnsureWiring(ctx context.Context, workerName, runtime string) (*ReMeWiring, error) {
	if !r.enabled() {
		return nil, nil
	}
	if runtime != "deepseek-harness" && runtime != "pi" {
		return nil, nil
	}
	view, status, err := r.fetchAgent(ctx, workerName)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		if !r.AutoProvision {
			return nil, nil // no row, no auto-provision: nothing to wire
		}
		if err := r.post(ctx, "/internal/v1/reme/agents/"+workerName); err != nil {
			return nil, fmt.Errorf("reme provision %s: %w", workerName, err)
		}
		view, status, err = r.fetchAgent(ctx, workerName)
		if err != nil {
			return nil, err
		}
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("reme agent %s lookup: HTTP %d", workerName, status)
	}
	if view.Status != "running" {
		if err := r.post(ctx, "/internal/v1/reme/agents/"+workerName+"/activate"); err != nil {
			return nil, fmt.Errorf("reme activate %s: %w", workerName, err)
		}
		view.Status = "running"
	}
	endpoint := r.ServiceBaseURL + view.Endpoint
	if runtime == "deepseek-harness" {
		if err := r.mergePatchEntry(ctx, workerName, "reme-memory", map[string]any{
			"endpoint":  endpoint,
			"authToken": view.AuthToken,
		}); err != nil {
			return nil, err
		}
		r.Logf("reme wiring replayed for worker %s (endpoint=%s)", workerName, endpoint)
	}
	return &ReMeWiring{Endpoint: endpoint, AuthToken: view.AuthToken}, nil
}

// RefreshWiring re-applies the live ReMe wiring to an EXISTING worker's
// durable profile-patch object. Unlike EnsureWiring it never provisions or
// activates the service-side agent: a controller start must not wake every
// reclaimed ReMe process just to reconcile an endpoint. The proxy activates
// a reclaimed process lazily on its first authenticated request.
//
// Only the controller-owned fields (endpoint, authToken) are rewritten; any
// other reme-memory config an operator set (autoMemoryEnabled, language,
// ...) is preserved. Returns changed=true when the durable object changed.
func (r *ReMeReplayer) RefreshWiring(ctx context.Context, workerName string) (*ReMeWiring, bool, error) {
	if !r.enabled() {
		return nil, false, nil
	}
	view, status, err := r.fetchAgent(ctx, workerName)
	if err != nil {
		return nil, false, err
	}
	if status == http.StatusNotFound {
		return nil, false, nil // no agent row: nothing to refresh
	}
	if status != http.StatusOK {
		return nil, false, fmt.Errorf("reme agent %s lookup: HTTP %d", workerName, status)
	}
	endpoint := r.ServiceBaseURL + view.Endpoint
	changed, err := r.refreshPatchEntry(ctx, workerName, "reme-memory", map[string]any{
		"endpoint":  endpoint,
		"authToken": view.AuthToken,
	})
	if err != nil {
		return nil, false, err
	}
	if changed {
		r.Logf("reme wiring refreshed for worker %s (endpoint=%s)", workerName, endpoint)
	}
	return &ReMeWiring{Endpoint: endpoint, AuthToken: view.AuthToken}, changed, nil
}

// ReMeMCPServerName is the mcp.servers entry name the Pi wiring uses (the
// existing name in the PoC-era Worker specs).
const ReMeMCPServerName = "reme"

// ApplyPiReMeWiring upserts the worker's "reme" MCP server entry (url =
// <endpoint>/mcp, per-agent bearer header) when the worker runs Pi. The
// controller derives the Pi runtime.yaml mcp.servers from the Worker spec and
// the Pi entrypoint renders .pi/mcp.json from it. Returns true when the spec
// was changed. Other runtimes are left untouched.
func ApplyPiReMeWiring(worker *v1beta1.Worker, wiring *ReMeWiring) bool {
	if worker == nil || wiring == nil || worker.Spec.Runtime != backend.RuntimePI {
		return false
	}
	entry := v1beta1.MCPServer{
		Name:      ReMeMCPServerName,
		URL:       wiring.Endpoint + "/mcp",
		Transport: "http",
		Headers:   map[string]string{"Authorization": "Bearer " + wiring.AuthToken},
	}
	for i := range worker.Spec.McpServers {
		if worker.Spec.McpServers[i].Name == entry.Name {
			worker.Spec.McpServers[i] = entry
			return true
		}
	}
	worker.Spec.McpServers = append(worker.Spec.McpServers, entry)
	return true
}

// fetchAgent calls GET /internal/v1/reme/agents/{id} on the service internal
// face. It returns the decoded view (nil on 404/5xx) plus the raw status code.
func (r *ReMeReplayer) fetchAgent(ctx context.Context, agentID string) (*ReMeAgentView, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		r.ServiceBaseURL+"/internal/v1/reme/agents/"+agentID, nil)
	if err != nil {
		return nil, 0, err
	}
	r.setInternalHeaders(req)
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("reme agent lookup: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return nil, http.StatusNotFound, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, resp.StatusCode, nil
	}
	view := &ReMeAgentView{}
	if err := json.Unmarshal(body, view); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("reme agent decode: %w", err)
	}
	return view, resp.StatusCode, nil
}

// post fires a bodiless POST (provision / :activate).
func (r *ReMeReplayer) post(ctx context.Context, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.ServiceBaseURL+path, bytes.NewReader(nil))
	if err != nil {
		return err
	}
	r.setInternalHeaders(req)
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func (r *ReMeReplayer) setInternalHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+r.Token)
	req.Header.Set("X-AT-Timestamp", time.Now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", newPushID())
}

// mergePatchEntry upserts one {id, config} loader patch entry into the
// worker's durable profile-patch object (the same document
// upsertDshPatchEntry persists; the container-side copy is owned by the
// entrypoint hydration). A missing object starts from an empty entry list.
func (r *ReMeReplayer) mergePatchEntry(ctx context.Context, workerName, entryID string, cfg map[string]any) error {
	key := "agents/" + workerName + "/runtime/dsh/profile-patch.yml"
	entries := []map[string]any{}
	raw, err := r.OSS.GetObject(ctx, key)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			// Any other read failure: writing over an unknown state risks
			// clobbering an existing entry, so fail closed.
			return fmt.Errorf("read profile-patch object %s: %w", key, err)
		}
	} else if err := yaml.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("unparseable profile-patch object %s: %w", key, err)
	}
	found := false
	for i := range entries {
		if entries[i]["id"] == entryID {
			entries[i]["config"] = cfg
			found = true
			break
		}
	}
	if !found {
		entries = append(entries, map[string]any{"id": entryID, "config": cfg})
	}
	encoded, err := yaml.Marshal(entries)
	if err != nil {
		return fmt.Errorf("encode profile-patch entry: %w", err)
	}
	if err := r.OSS.PutObject(ctx, key, encoded); err != nil {
		return fmt.Errorf("write profile-patch object %s: %w", key, err)
	}
	return nil
}

// refreshPatchEntry merges only fields into an existing durable loader patch
// entry, preserving any other config keys. A missing object or entry starts
// from an empty list/entry. It returns true when the object was rewritten.
func (r *ReMeReplayer) refreshPatchEntry(ctx context.Context, workerName, entryID string, fields map[string]any) (bool, error) {
	key := "agents/" + workerName + "/runtime/dsh/profile-patch.yml"
	entries := []map[string]any{}
	raw, err := r.OSS.GetObject(ctx, key)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			// Same fail-closed rule as mergePatchEntry: never write over an
			// unknown state.
			return false, fmt.Errorf("read profile-patch object %s: %w", key, err)
		}
	} else if err := yaml.Unmarshal(raw, &entries); err != nil {
		return false, fmt.Errorf("unparseable profile-patch object %s: %w", key, err)
	}
	changed := false
	found := false
	for i := range entries {
		if entries[i]["id"] != entryID {
			continue
		}
		found = true
		cfg, ok := entries[i]["config"].(map[string]any)
		if !ok || cfg == nil {
			cfg = map[string]any{}
		}
		for k, v := range fields {
			if !reflect.DeepEqual(cfg[k], v) {
				cfg[k] = v
				changed = true
			}
		}
		entries[i]["config"] = cfg
		break
	}
	if !found {
		cfg := map[string]any{}
		for k, v := range fields {
			cfg[k] = v
		}
		entries = append(entries, map[string]any{"id": entryID, "config": cfg})
		changed = true
	}
	if !changed {
		return false, nil
	}
	encoded, err := yaml.Marshal(entries)
	if err != nil {
		return false, fmt.Errorf("encode profile-patch entry: %w", err)
	}
	if err := r.OSS.PutObject(ctx, key, encoded); err != nil {
		return false, fmt.Errorf("write profile-patch object %s: %w", key, err)
	}
	return true, nil
}
