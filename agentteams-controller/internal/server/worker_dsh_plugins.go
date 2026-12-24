// Package server — DSH profile plugin management surface (controller-side).
//
// DeepSeek-harness workers run the headless DSH profile, which has no
// management surface of its own: no Host API listener (the headless bundle
// never opens a port), no agent-side plugin-manager tool (disabled in the
// base bundle's cordis.patch.yml), and no hot module replacement — every
// profile change applies at the next DSH process start. The controller is
// therefore the only writer, and it performs changes through the worker
// container with DSH's own CLI, which runs pnpm in the profile directory
// under DSH's package.json file lock, applies the engines.dsh version
// gate, and reconciles bundle activation after a successful operation:
//
//	dsh plugin --profile headless add <spec>      install / install-over
//	dsh plugin --profile headless remove <pkg>    uninstall
//
// enable/disable have no CLI verb (dsh plugin forwards to pnpm), so the
// controller performs them as file-level writes of the profile's
// cordis.patch.yml — the loader patch/disable layer DSH's own
// plugin-manager tool writes through writePluginEnabled. disable upserts
// an override entry {id, disabled: true} in the patch sequence; enable
// removes such an override so the plugin's own default from the bundle
// layers applies again. As with the CLI operations, the change takes
// effect at the apply-restart that follows (headless bundles disable
// HMR by design).
//
// Entry-config writes (the dsh-config-surface PUT and PutPluginConfig) only
// rewrite the same loader patch layer. Each new DSH process reads that layer
// at process start and the DSH bridge spawns a fresh process per turn, so
// those writes report applies=next-turn/restartRequired=false and do not
// restart the worker. Plugin install/remove and profile enable/disable
// operations above still perform the apply-restart.
//
// The CLI runs against the RUNNING container: docker exec requires a
// running container, and a headless profile is startup-only — a running
// DSH process never mutates its profile files, so the CLI's file lock has
// no DSH-side competitor. After a successful CLI operation the handler
// restarts the worker container (the same stop+start pair as the /restart
// lifecycle verb) so the new profile state takes effect; the restart is
// part of the operation's definition of success. On CLI failure no restart
// happens: a failed pnpm operation leaves the manifest unchanged, so the
// worker keeps running its previous state.
//
// Routes (fixed; embedded mode only — the exec capability is
// docker-backend only, so kube-mode deployments answer a uniform 503 that
// cannot be used to probe worker existence):
//
//	GET  /api/v1/workers/{name}/dsh-plugins                    read inventory
//	POST /api/v1/workers/{name}/dsh-plugins/operations         {"action","spec"|"package"} -> 202 + task_id
//	GET  /api/v1/workers/{name}/dsh-plugins/operations/{task}  task state
//
// Discipline mirrors the worker coding-CLI surface (worker_coding_cli.go):
// embedded-mode gate, team scope (the findTeamMember predicate), team
// leaders read-only, one operation per worker at a time (busy gate),
// async task with an in-memory task map (pnpm operations can take minutes
// on a weak box), audit-logged mutations.
//
// Runtime gate: only deepseek-harness workers expose this surface (400 for
// any other runtime, before any container access).
//
// The GET view reads the profile's package.json (dependencies = source
// specs; dsh.profile.bundles = the active bundle list) and
// cordis.patch.yml (the loader patch/disable layer) via one container exec
// and reports the inventory verbatim; it never mutates. The "source"
// field of a plugin entry is the dependency spec from package.json, not a
// resolved version (resolving it would require a second pass over
// node_modules metadata).
package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// dshPluginsExecTimeout bounds synchronous exec calls (the inventory
	// read: two cats inside one sh -c).
	dshPluginsExecTimeout = 30 * time.Second
	// dshPluginsOpTimeout bounds one CLI operation. DSH's own pnpm
	// registry-lookup timeout inside the CLI is 120s; a small-package
	// npm/git install is expected well under the controller bound.
	dshPluginsOpTimeout = 10 * time.Minute
	// dshPluginsOutputTail caps the CLI output retained on a task — the
	// tail carries the actionable lines (pnpm error + diagnostics path).
	dshPluginsOutputTail = 8192
	// dshPluginsTaskTTL prunes finished tasks from memory.
	dshPluginsTaskTTL = 2 * time.Hour
)

var (
	// dshPluginSpecPattern validates an install spec (package name,
	// name@version, git URL, or local tgz path). It is a character
	// allow-list that excludes whitespace and shell metacharacters; the
	// spec additionally only ever reaches the container as $1 of an sh
	// -c, never spliced into the script text.
	dshPluginSpecPattern = regexp.MustCompile(`^[A-Za-z0-9@:/._~+*?!,\[\]=^-]{1,512}$`)
	// dshPluginNamePattern validates a bare package name for remove
	// (scoped @org/name or unscoped name, lowercase per npm convention).
	dshPluginNamePattern = regexp.MustCompile(`^(@[a-z0-9][a-z0-9-]*(?:\.[a-z0-9-]+)*\/)?[a-z0-9][a-z0-9-]*(?:\.[a-z0-9-]+)*$`)
	// dshPluginIDPattern validates a plugin entry id for enable/disable
	// (the composition identity the loader matches on — usually the
	// plugin package name). It is a character allow-list that excludes
	// whitespace and shell metacharacters; the id only ever reaches the
	// container as $1 of an sh -c.
	dshPluginIDPattern = regexp.MustCompile(`^[A-Za-z0-9@:._~-]{1,256}$`)
)

// dshPluginExecer is the minimal backend capability this handler needs
// (the Docker backend implements it in embedded mode; the kubernetes
// backend does not expose container exec, which is why the surface is
// embedded-gated).
type dshPluginExecer interface {
	Exec(ctx context.Context, name string, command []string, timeout time.Duration) (string, string, int, error)
}

// dshPluginHandler executes DSH profile plugin operations on
// deepseek-harness workers.
type dshPluginStore interface {
	PutObject(ctx context.Context, key string, data []byte) error
}

type dshPluginHandler struct {
	client    client.Client
	namespace string
	kubeMode  string
	audit     *audit.Client
	store     dshPluginStore

	// execBackend resolves the worker's exec-capable backend. Injectable
	// for tests; the default reads from the backend registry.
	execBackend func(ctx context.Context, name string) (dshPluginExecer, error)
	// stopAndStart performs the apply-restart after a successful CLI
	// operation. Injectable for tests; the default uses the detected
	// backend's Stop/Start (the same pair the /restart lifecycle verb
	// uses).
	stopAndStart func(ctx context.Context, name string) error

	// Operation tasks (in-memory; a controller restart drops in-flight
	// state, the same property as the coding-CLI task map).
	tasksMu   sync.Mutex
	tasks     map[string]*dshPluginTask
	lastPrune time.Time

	// patchLocks holds one *sync.Mutex per worker name. Every writer that
	// rewrites the whole cordis.patch.yml file (the two config PUT
	// endpoints and the enable/disable operation) must hold this lock
	// across its read-modify-write, or concurrent saves clobber each
	// other's entries. The zero value is ready to use.
	patchLocks sync.Map

	// patchWrites counts in-flight config PUTs per worker. It is guarded
	// by tasksMu and read by the operation busy gate, so a config save and
	// an install/remove/enable/disable operation cannot interleave their
	// container and OSS writes. The map is bounded by in-flight writes.
	patchWrites map[string]int
}

type dshPluginTask struct {
	worker     string
	action     string // install | remove
	arg        string // spec (install) or package name (remove)
	state      string // running | restarting | done | failed
	exitCode   int
	output     string // tail of stdout+stderr
	restarted  bool   // the apply-restart was performed
	finishedAt time.Time
}

// NewDshPluginsHandler creates the handler with the default backend
// resolution from the registry (the auto-detected worker backend — docker
// in embedded mode — matching how lifecycle_handler resolves its backend).
func NewDshPluginsHandler(c client.Client, namespace, kubeMode string, ac *audit.Client, store dshPluginStore, reg *backend.Registry) *dshPluginHandler {
	h := &dshPluginHandler{
		client:      c,
		namespace:   namespace,
		kubeMode:    kubeMode,
		audit:       ac,
		store:       store,
		tasks:       map[string]*dshPluginTask{},
		patchWrites: map[string]int{},
	}
	h.execBackend = func(ctx context.Context, _ string) (dshPluginExecer, error) {
		if reg == nil {
			return nil, fmt.Errorf("no worker backend available")
		}
		b := reg.DetectWorkerBackend(ctx)
		if b == nil {
			return nil, fmt.Errorf("no worker backend available")
		}
		eb, ok := b.(dshPluginExecer)
		if !ok {
			return nil, fmt.Errorf("worker backend %q does not support container exec", b.Name())
		}
		return eb, nil
	}
	h.stopAndStart = func(ctx context.Context, name string) error {
		if reg == nil {
			return fmt.Errorf("no worker backend available")
		}
		b := reg.DetectWorkerBackend(ctx)
		if b == nil {
			return fmt.Errorf("no worker backend available")
		}
		// Only a missing container is ignored (nothing to stop); any other
		// stop failure means the old container may still be running, so a
		// start would 304 and the change would not take effect — the same
		// discipline as the /restart lifecycle verb.
		if err := b.Stop(ctx, name); err != nil && !errors.Is(err, backend.ErrNotFound) {
			return fmt.Errorf("stop worker: %w", err)
		}
		if err := b.Start(ctx, name); err != nil {
			return fmt.Errorf("start worker: %w", err)
		}
		return nil
	}
	return h
}

// dshPluginScope validates the worker name, enforces embedded mode and the
// deepseek-harness runtime gate plus team scope, and resolves the
// exec-capable backend. Mirrors the coding-cli and worker-packages
// pipelines.
func (h *dshPluginHandler) dshPluginScope(w http.ResponseWriter, r *http.Request, name string) (dshPluginExecer, *v1beta1.Worker, bool) {
	if name == "" || !workerNamePattern.MatchString(name) {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required and must be a valid DNS label")
		return nil, nil, false
	}
	// Uniform 503 in non-embedded mode: the exec capability is
	// docker-backend only, and a uniform answer keeps worker existence
	// unprobed — same discipline as the coding-CLI and checkpoint surfaces.
	if h.kubeMode != "embedded" {
		httputil.WriteError(w, http.StatusServiceUnavailable, "DSH plugin management requires embedded mode")
		return nil, nil, false
	}
	var worker v1beta1.Worker
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return nil, nil, false
		}
		writeK8sError(w, "get worker dsh-plugins", err)
		return nil, nil, false
	}
	// Runtime gate: the headless profile + dsh plugin CLI exist only on
	// deepseek-harness workers; anything else is 400 before any container
	// access (inverted against the plugin registry, which is pi-only).
	if rt := worker.Spec.Runtime; rt != backend.RuntimeDeepSeekHarness {
		httputil.WriteError(w, http.StatusBadRequest, "DSH plugin management is only supported for deepseek-harness workers")
		return nil, nil, false
	}
	// Team scope: same boundary as the plugin registry (standalone workers
	// hide from team-scoped callers as 404; L3 humans may read exactly
	// their assigned workers).
	teamObj, _, _, err := findTeamMember(r.Context(), h.client, h.namespace, name)
	if err != nil {
		writeK8sError(w, "get worker dsh-plugins", err)
		return nil, nil, false
	}
	teamName := ""
	if teamObj != nil {
		teamName = teamObj.Name
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil &&
		(caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman) {
		allowed := caller.TeamMatches(teamName)
		if !allowed && r.Method == http.MethodGet {
			allowed = caller.WorkerReadable(teamName, name)
		}
		if !allowed {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return nil, nil, false
		}
	}
	eb, err := h.execBackend(r.Context(), name)
	if err != nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "worker exec backend unavailable: "+err.Error())
		return nil, nil, false
	}
	return eb, &worker, true
}

// dshProfileDirShell computes the headless profile directory inside the
// container, mirroring the worker entrypoint's own resolution (WORKER_HOME
// from AGENTTEAMS_WORKER_HOME when the controller set it, else the default
// /root/agentteams-fs/agents/<worker-name>).
const dshProfileDirShell = `W=${AGENTTEAMS_WORKER_NAME:-}; D="${AGENTTEAMS_WORKER_HOME:-/root/agentteams-fs/agents/$W}/.dsh/profiles/headless"`

// dshEntryCount counts the composed profile entries via --dump-config
// without returning any composed value. It is best-effort: a failed count
// leaves entry_count absent rather than failing the schema read.
func dshEntryCount(ctx context.Context, eb dshPluginExecer, name, home string) int {
	cmd := []string{"sh", "-c", "DSH_HOME=" + home + " dsh --profile headless --dump-config | grep -c '^- id:'"}
	out, _, exit, err := eb.Exec(ctx, name, cmd, dshPluginsExecTimeout)
	if err != nil || exit != 0 {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// Schema returns the read-only DSH profile config schema for one worker.
// It runs `dsh --dump-config-schema` inside the worker and returns the raw
// JSON Schema plus a content hash. It never returns composed config values
// (those can carry secrets).
func (h *dshPluginHandler) Schema(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	eb, _, ok := h.dshPluginScope(w, r, name)
	if !ok {
		return
	}
	home := "/root/agentteams-fs/agents/" + name + "/.dsh"
	cmd := []string{"sh", "-c", "DSH_HOME=" + home + " dsh --profile headless --dump-config-schema | head -c 4000000"}
	out, stderr, exit, err := eb.Exec(r.Context(), name, cmd, dshPluginsExecTimeout)
	if err != nil || exit != 0 {
		httputil.WriteError(w, http.StatusBadGateway, "dsh schema dump failed: "+strings.TrimSpace(stderr))
		return
	}
	var schema any
	if err := json.Unmarshal([]byte(out), &schema); err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "dsh schema dump is not valid JSON")
		return
	}
	sum := sha256.Sum256([]byte(out))
	entryCount := dshEntryCount(r.Context(), eb, name, home)
	body := map[string]any{
		"worker":        name,
		"read_only":     true,
		"source":        "dsh --profile headless --dump-config-schema",
		"schema_sha256": hex.EncodeToString(sum[:]),
		"schema":        schema,
	}
	if entryCount > 0 {
		body["entry_count"] = entryCount
	}
	httputil.WriteJSON(w, http.StatusOK, body)
}

// List serves GET /api/v1/workers/{name}/dsh-plugins: the profile
// inventory read from the container (package.json dependencies + the
// active bundle list + the patch layer).
func (h *dshPluginHandler) List(w http.ResponseWriter, r *http.Request) {
	eb, _, ok := h.dshPluginScope(w, r, r.PathValue("name"))
	if !ok {
		return
	}
	name := r.PathValue("name")
	cmd := []string{"sh", "-c", dshProfileDirShell +
		`; echo ===PKG===; cat "$D/package.json" 2>/dev/null; echo; echo ===PATCH===; cat "$D/cordis.patch.yml" 2>/dev/null; echo; exit 0`}
	out, _, exit, err := eb.Exec(r.Context(), name, cmd, dshPluginsExecTimeout)
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "worker exec failed: "+err.Error())
		return
	}
	if exit != 0 {
		// The profile directory may not exist yet on a worker that has
		// never started DSH: report an empty (not error) inventory so the
		// frontend can show "no plugins installed".
		writeDshPluginsJSON(w, http.StatusOK, map[string]interface{}{
			"worker": name, "profile": "headless", "initialized": false,
			"plugins": []interface{}{}, "bundles": []interface{}{},
			"patchLayer": []interface{}{}, "patchLayerRaw": "",
		})
		return
	}
	view, err := parseDshProfileReadout(name, out)
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "unparseable profile readout: "+err.Error())
		return
	}
	writeDshPluginsJSON(w, http.StatusOK, view)
}

// parseDshProfileReadout splits the marker-delimited readout and builds
// the inventory view.
func parseDshProfileReadout(workerName, out string) (map[string]interface{}, error) {
	pkgRaw, patchRaw := "", ""
	if i := strings.Index(out, "===PKG==="); i >= 0 {
		rest := out[i+len("===PKG==="):]
		if j := strings.Index(rest, "===PATCH==="); j >= 0 {
			pkgRaw = strings.TrimSpace(rest[:j])
			patchRaw = strings.TrimSpace(rest[j+len("===PATCH==="):])
		}
	}
	view := map[string]interface{}{
		"worker":        workerName,
		"profile":       "headless",
		"initialized":   pkgRaw != "",
		"plugins":       []interface{}{},
		"bundles":       []interface{}{},
		"patchLayer":    []interface{}{},
		"patchLayerRaw": "",
	}
	if pkgRaw == "" {
		return view, nil
	}
	var doc struct {
		Dependencies map[string]string `json:"dependencies"`
		Dsh          struct {
			Profile struct {
				Bundles []string `json:"bundles"`
			} `json:"profile"`
		} `json:"dsh"`
	}
	if err := json.Unmarshal([]byte(pkgRaw), &doc); err != nil {
		return nil, fmt.Errorf("profile package.json: %w", err)
	}
	active := map[string]bool{}
	bundles := []interface{}{}
	for _, b := range doc.Dsh.Profile.Bundles {
		active[b] = true
		bundles = append(bundles, b)
	}
	view["bundles"] = bundles

	pluginNames := make([]string, 0, len(doc.Dependencies))
	for depName := range doc.Dependencies {
		pluginNames = append(pluginNames, depName)
	}
	sort.Strings(pluginNames)
	plugins := []interface{}{}
	for _, depName := range pluginNames {
		plugins = append(plugins, map[string]interface{}{
			"name":   depName,
			"source": doc.Dependencies[depName],
			"active": active[depName],
		})
	}
	view["plugins"] = plugins
	view["patchLayerRaw"] = patchRaw
	if patchRaw != "" {
		var patchEntries []interface{}
		if err := yaml.Unmarshal([]byte(patchRaw), &patchEntries); err == nil {
			view["patchLayer"] = patchEntries
		} else {
			// A non-array patch layer (single entry or complex document) is
			// reported as a one-entry list of the raw document so the view
			// stays uniform; the raw string is always available.
			var docYAML interface{}
			if err2 := yaml.Unmarshal([]byte(patchRaw), &docYAML); err2 == nil {
				view["patchLayer"] = []interface{}{docYAML}
			}
		}
	}
	return view, nil
}

// Detail serves GET /api/v1/workers/{name}/dsh-plugins/{plugin}: the
// plugin package manifest plus the loader patch entry that targets it.
// The manifest is the plugin interface declaration (exports, dsh config,
// peer dependencies); the patch entry is the controller-visible config.
func (h *dshPluginHandler) Detail(w http.ResponseWriter, r *http.Request) {
	name, plugin := r.PathValue("name"), r.PathValue("plugin")
	if !dshPluginNamePattern.MatchString(plugin) {
		httputil.WriteError(w, http.StatusBadRequest, "invalid plugin name")
		return
	}
	eb, _, ok := h.dshPluginScope(w, r, name)
	if !ok {
		return
	}
	cmd := []string{"sh", "-c", dshProfileDirShell + `; echo ===MANIFEST===; cat "$D/node_modules/$1/package.json" 2>/dev/null; echo; echo ===PATCH===; cat "$D/cordis.patch.yml" 2>/dev/null; exit 0`, "--", plugin}
	out, _, _, err := eb.Exec(r.Context(), name, cmd, dshPluginsExecTimeout)
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "worker exec failed: "+err.Error())
		return
	}
	manifestRaw, patchRaw := "", ""
	if i := strings.Index(out, "===MANIFEST==="); i >= 0 {
		rest := out[i+len("===MANIFEST==="):]
		if j := strings.Index(rest, "===PATCH==="); j >= 0 {
			manifestRaw, patchRaw = strings.TrimSpace(rest[:j]), strings.TrimSpace(rest[j+len("===PATCH==="):])
		}
	}
	view := map[string]interface{}{"worker": name, "plugin": plugin, "initialized": manifestRaw != ""}
	if manifestRaw != "" {
		var manifest map[string]interface{}
		if err := json.Unmarshal([]byte(manifestRaw), &manifest); err != nil {
			httputil.WriteError(w, http.StatusBadGateway, "unparseable plugin manifest: "+err.Error())
			return
		}
		view["manifest"] = manifest
		interfaces := []interface{}{}
		if exports, ok := manifest["exports"].(map[string]interface{}); ok {
			keys := make([]string, 0, len(exports))
			for key := range exports {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				interfaces = append(interfaces, key)
			}
		}
		view["interfaces"] = interfaces
		if dsh, ok := manifest["dsh"].(map[string]interface{}); ok {
			if schema, ok := dsh["configSchema"]; ok {
				view["configSchema"] = schema
			}
		}
	}
	if patchRaw != "" {
		var entries []interface{}
		if err := yaml.Unmarshal([]byte(patchRaw), &entries); err == nil {
			for _, entry := range entries {
				if m, ok := entry.(map[string]interface{}); ok && m["id"] == plugin {
					view["config"] = entry
					break
				}
			}
		}
	}
	httputil.WriteJSON(w, http.StatusOK, view)
}

// PutPluginConfig serves PUT /api/v1/workers/{name}/dsh-plugins/config.
// It updates the plugin's loader patch entry (the controller-visible
// configuration). The next DSH process reads the profile patch layer, so the
// write reports applies=next-turn and restartRequired=false.
func (h *dshPluginHandler) PutPluginConfig(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	eb, _, ok := h.dshPluginScope(w, r, name)
	if !ok {
		return
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil && caller.Role == authpkg.RoleTeamLeader {
		httputil.WriteError(w, http.StatusForbidden, "team leaders have read-only access to DSH plugin management")
		return
	}
	body, ok := readDshPluginsBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Plugin string                 `json:"plugin"`
		Config map[string]interface{} `json:"config"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Plugin == "" || req.Config == nil {
		httputil.WriteError(w, http.StatusBadRequest, "plugin and a JSON object config are required")
		return
	}
	if !dshPluginNamePattern.MatchString(req.Plugin) {
		httputil.WriteError(w, http.StatusBadRequest, "invalid plugin name")
		return
	}
	if !h.beginPatchWrite(name) {
		httputil.WriteError(w, http.StatusConflict, "a DSH plugin operation is already running for this worker")
		return
	}
	defer h.endPatchWrite(name)
	if err := h.upsertDshPatchEntry(r.Context(), eb, name, req.Plugin, req.Config); err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, errDshPatchEncode):
			status = http.StatusInternalServerError
		case errors.Is(err, errDshPatchStoreUnavailable):
			status = http.StatusServiceUnavailable
		}
		httputil.WriteError(w, status, err.Error())
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]interface{}{
		"ok": true, "plugin": req.Plugin,
		"applies":         string(dshEntryConfigApplies()),
		"restartRequired": dshEntryConfigRequiresRestart(),
	})
}

// Errors whose HTTP status differs between the two config write endpoints;
// every other upsert failure is reported as Bad Gateway by both.
var (
	errDshPatchEncode           = errors.New("encode patch layer failed")
	errDshPatchStoreUnavailable = errors.New("config store unavailable")
)

// upsertDshPatchEntry replaces (or appends) one {id, config} loader patch
// entry in the worker's cordis.patch.yml and persists the same document to
// OSS. It is the single write path shared by PutPluginConfig and
// PutEntryConfig. The per-worker lock spans the whole read-modify-write so a
// concurrent save cannot overwrite an entry it has not seen. The container
// file and the OSS copy are still written in sequence (not transactionally):
// an OSS failure leaves the container file updated and returns an error.
func (h *dshPluginHandler) upsertDshPatchEntry(ctx context.Context, eb dshPluginExecer, name, entryID string, cfg map[string]any) error {
	lock := h.patchWriteLock(name)
	lock.Lock()
	defer lock.Unlock()

	entries, err := dshPatchReadEntries(ctx, eb, name)
	if err != nil {
		return err
	}
	entries = dshPatchUpsertEntry(entries, entryID, cfg)
	encoded, err := dshPatchWriteEntries(ctx, eb, name, entries)
	if err != nil {
		return err
	}
	if h.store == nil {
		return errDshPatchStoreUnavailable
	}
	if err := h.store.PutObject(ctx, "agents/"+name+"/runtime/dsh/profile-patch.yml", encoded); err != nil {
		return fmt.Errorf("persist patch layer failed: %v", err)
	}
	return nil
}

// dshPatchReadEntries reads the worker's cordis.patch.yml loader patch layer
// from the running container. A missing file is an empty layer (the profile
// template always seeds one, but a cleared layer is not an error).
func dshPatchReadEntries(ctx context.Context, eb dshPluginExecer, name string) ([]map[string]any, error) {
	read := []string{"sh", "-c", dshProfileDirShell + `; cat "$D/cordis.patch.yml" 2>/dev/null; exit 0`}
	out, _, _, err := eb.Exec(ctx, name, read, dshPluginsExecTimeout)
	if err != nil {
		return nil, fmt.Errorf("worker exec failed: %w", err)
	}
	entries := []map[string]any{}
	if strings.TrimSpace(out) != "" {
		if err := yaml.Unmarshal([]byte(out), &entries); err != nil {
			return nil, fmt.Errorf("unparseable patch layer: %w", err)
		}
	}
	return entries, nil
}

// dshPatchUpsertEntry replaces (or appends) one {id, config} loader patch
// entry, preserving the order of every other entry.
func dshPatchUpsertEntry(entries []map[string]any, entryID string, cfg map[string]any) []map[string]any {
	for i := range entries {
		if entries[i]["id"] == entryID {
			entries[i]["config"] = cfg
			return entries
		}
	}
	return append(entries, map[string]any{"id": entryID, "config": cfg})
}

// dshPatchWriteEntries encodes and writes the loader patch layer into the
// running container. It returns the encoded bytes so the caller can persist
// the identical document to OSS.
func dshPatchWriteEntries(ctx context.Context, eb dshPluginExecer, name string, entries []map[string]any) ([]byte, error) {
	encoded, err := yaml.Marshal(entries)
	if err != nil {
		return nil, errDshPatchEncode
	}
	payload := base64.StdEncoding.EncodeToString(encoded)
	write := []string{"sh", "-c", dshProfileDirShell + `; printf %s "$1" | base64 -d > "$D/cordis.patch.yml"`, "--", payload}
	if _, stderr, exit, err := eb.Exec(ctx, name, write, dshPluginsExecTimeout); err != nil || exit != 0 {
		return nil, fmt.Errorf("write patch layer failed: %s", stderr)
	}
	return encoded, nil
}

// patchWriteLock returns the mutex serializing patch-layer writes for one
// worker. Entries are never removed; the map is bounded by the number of
// workers the controller has served in this process.
func (h *dshPluginHandler) patchWriteLock(name string) *sync.Mutex {
	value, _ := h.patchLocks.LoadOrStore(name, &sync.Mutex{})
	return value.(*sync.Mutex)
}

// beginPatchWrite reserves the worker's config-write gate. It checks the
// operation busy gate under tasksMu, so an operation cannot start between
// the check and the reservation (StartOperation checks patchWrites under the
// same mutex). On success the caller must call endPatchWrite.
func (h *dshPluginHandler) beginPatchWrite(name string) bool {
	h.tasksMu.Lock()
	defer h.tasksMu.Unlock()
	for _, t := range h.tasks {
		if (t.state == "running" || t.state == "restarting") && t.worker == name {
			return false
		}
	}
	if h.patchWrites == nil {
		h.patchWrites = map[string]int{}
	}
	h.patchWrites[name]++
	return true
}

func (h *dshPluginHandler) endPatchWrite(name string) {
	h.tasksMu.Lock()
	defer h.tasksMu.Unlock()
	if h.patchWrites[name] <= 1 {
		delete(h.patchWrites, name)
		return
	}
	h.patchWrites[name]--
}

// StartOperation serves POST /api/v1/workers/{name}/dsh-plugins/operations.
func (h *dshPluginHandler) StartOperation(w http.ResponseWriter, r *http.Request) {
	eb, _, ok := h.dshPluginScope(w, r, r.PathValue("name"))
	if !ok {
		return
	}
	name := r.PathValue("name")
	caller := authpkg.CallerFromContext(r.Context())
	if caller != nil && caller.Role == authpkg.RoleTeamLeader {
		httputil.WriteError(w, http.StatusForbidden, "team leaders have read-only access to DSH plugin management")
		return
	}
	var req struct {
		Action  string `json:"action"`
		Spec    string `json:"spec"`    // install: package spec
		Package string `json:"package"` // remove: package name
		Plugin  string `json:"plugin"`  // enable/disable: plugin entry id
	}
	body, ok := readDshPluginsBody(w, r)
	if !ok {
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "request body must be JSON: "+err.Error())
		return
	}
	var arg string
	switch req.Action {
	case "install":
		if req.Spec == "" {
			httputil.WriteError(w, http.StatusBadRequest, "install requires a non-empty spec")
			return
		}
		if !dshPluginSpecPattern.MatchString(req.Spec) {
			httputil.WriteError(w, http.StatusBadRequest, "invalid package spec")
			return
		}
		arg = req.Spec
	case "remove":
		if req.Package == "" {
			httputil.WriteError(w, http.StatusBadRequest, "remove requires a non-empty package name")
			return
		}
		if !dshPluginNamePattern.MatchString(req.Package) {
			httputil.WriteError(w, http.StatusBadRequest, "invalid package name")
			return
		}
		arg = req.Package
	case "enable", "disable":
		if req.Plugin == "" {
			httputil.WriteError(w, http.StatusBadRequest, req.Action+" requires a non-empty plugin entry id")
			return
		}
		if !dshPluginIDPattern.MatchString(req.Plugin) {
			httputil.WriteError(w, http.StatusBadRequest, "invalid plugin entry id")
			return
		}
		arg = req.Plugin
	default:
		httputil.WriteError(w, http.StatusBadRequest, `action must be "install", "remove", "enable", or "disable"`)
		return
	}

	// Busy gate: one DSH plugin operation per worker at a time (the DSH
	// CLI's own package.json file lock is the second layer).
	h.tasksMu.Lock()
	for _, t := range h.tasks {
		if (t.state == "running" || t.state == "restarting") && t.worker == name {
			h.tasksMu.Unlock()
			httputil.WriteError(w, http.StatusConflict, "a DSH plugin operation is already running for this worker")
			return
		}
	}
	if h.patchWrites[name] > 0 {
		h.tasksMu.Unlock()
		httputil.WriteError(w, http.StatusConflict, "a DSH configuration write is in progress for this worker")
		return
	}
	h.pruneTasksLocked()
	taskID := newDshPluginTaskID()
	h.tasks[taskID] = &dshPluginTask{worker: name, action: req.Action, arg: arg, state: "running"}
	h.tasksMu.Unlock()

	h.auditDshPluginsWrite(r.Context(), name, req.Action, arg, caller)
	log.FromContext(r.Context()).Info("worker dsh plugin operation started",
		"worker", name, "action", req.Action, "arg", arg, "task", taskID, "actor", authzActor(caller))

	go h.runOperation(name, eb, taskID, req.Action, arg)
	writeDshPluginsJSON(w, http.StatusAccepted, map[string]interface{}{
		"task_id": taskID, "worker": name, "action": req.Action,
		"spec": req.Spec, "package": req.Package, "plugin": req.Plugin, "state": "running",
	})
}

// runOperation executes the CLI operation and the apply-restart. It runs in
// its own goroutine with a fresh context (the request context is already
// cancelled by the time the 202 has been written).
func (h *dshPluginHandler) runOperation(name string, eb dshPluginExecer, taskID, action, arg string) {
	ctx := context.Background()

	// 1. Ensure the container is started: docker exec requires a running
	//    container, and a worker in Stopped/Sleeping state has no running
	//    container. Start is idempotent for docker (304 when already
	//    running).
	if wb := h.detectedWorkerBackend(ctx); wb != nil {
		if res, err := wb.Status(ctx, name); err == nil && res != nil {
			switch res.Status {
			case backend.StatusStopped, backend.StatusSleeping, backend.StatusNotFound:
				if err := wb.Start(ctx, name); err != nil && !errors.Is(err, backend.ErrNotFound) {
					h.finishTask(taskID, "failed", -1, "start worker container: "+err.Error(), false)
					return
				}
			}
		}
	}

	// 2. Perform the change. install/remove run through the DSH CLI;
	//    enable/disable are file-level writes of the profile's
	//    cordis.patch.yml (no CLI verb exists for them), executed by
	//    togglePluginLayer and reported through the same tail/exit
	//    variables so the shared apply-restart below applies to both.
	var tail string
	exit := 0
	if action == "enable" || action == "disable" {
		var changed bool
		tail, changed, exit = h.togglePluginLayer(ctx, name, eb, action, arg)
		if exit != 0 {
			// File-level failure: the patch layer was not written (the
			// write happens only after a successful read + compute), so
			// the worker keeps its previous state and is NOT restarted.
			h.finishTask(taskID, "failed", -1, tail, false)
			log.FromContext(ctx).Info("worker dsh plugin toggle failed", "worker", name, "task", taskID, "action", action)
			return
		}
		if !changed {
			// No file change: the plugin already carries the requested
			// state, so no apply-restart is needed.
			h.finishTask(taskID, "done", 0, tail, false)
			log.FromContext(ctx).Info("worker dsh plugin toggle no-op", "worker", name, "task", taskID, "action", action)
			return
		}
	} else {
		// The CLI. The user argument only ever reaches $1 of the sh -c;
		// the script text is fixed. DSH_HOME is resolved exactly like the
		// worker entrypoint resolves it. The HTTP actions map onto pnpm
		// verbs passed through the DSH CLI (dsh plugin <args> forwards
		// non-exemption arguments to pnpm inside the profile under its
		// file lock and engines.dsh gate): install -> add, remove -> remove.
		cliVerb := "add"
		if action == "remove" {
			cliVerb = "remove"
		}
		cmd := []string{"sh", "-c",
			`W=${AGENTTEAMS_WORKER_NAME:?AGENTTEAMS_WORKER_NAME unset}; ` +
				`export DSH_HOME="${AGENTTEAMS_WORKER_HOME:-/root/agentteams-fs/agents/$W}/.dsh"; ` +
				`exec dsh plugin --profile headless ` + cliVerb + ` "$1"`, "sh", arg}
		stdout, stderr, cliExit, err := eb.Exec(ctx, name, cmd, dshPluginsOpTimeout)
		combined := stdout
		if stderr != "" {
			combined = combined + "\n[stderr]\n" + stderr
		}
		tail = combined
		if len(tail) > dshPluginsOutputTail {
			tail = "…[truncated]\n" + tail[len(tail)-dshPluginsOutputTail:]
		}
		if err != nil {
			h.finishTask(taskID, "failed", -1, "worker exec failed: "+err.Error()+"\n"+tail, false)
			log.FromContext(ctx).Error(err, "worker dsh plugin operation failed (exec)", "worker", name, "task", taskID)
			return
		}
		if cliExit != 0 {
			// Failed pnpm operation: the profile manifest is unchanged, so
			// the worker keeps its previous state and is NOT restarted.
			h.finishTask(taskID, "failed", cliExit, tail, false)
			log.FromContext(ctx).Info("worker dsh plugin operation failed (cli)", "worker", name, "task", taskID, "exit", cliExit)
			return
		}
	}

	// 3. Apply-restart (stop + start), the same pair as /restart.
	h.tasksMu.Lock()
	if t := h.tasks[taskID]; t != nil {
		t.state = "restarting"
	}
	h.tasksMu.Unlock()
	if err := h.stopAndStart(ctx, name); err != nil {
		// The CLI change is on disk but the worker could not be restarted:
		// report failed with the restart error. The profile state is new,
		// so the caller can recover via /restart. No rollback — the CLI
		// gives us no undo operation.
		h.finishTask(taskID, "failed", exit, tail+"\n[restart] "+err.Error(), false)
		log.FromContext(ctx).Info("worker dsh plugin apply-restart failed", "worker", name, "task", taskID, "error", err.Error())
		return
	}
	h.markWorkerRunning(ctx, name)
	h.finishTask(taskID, "done", exit, tail, true)
	log.FromContext(ctx).Info("worker dsh plugin operation applied", "worker", name, "task", taskID, "action", action)
}

// togglePluginLayer performs plugin enable/disable as a file-level write
// of the profile's cordis.patch.yml — the loader patch/disable layer
// DSH's own plugin-manager tool writes through writePluginEnabled. There
// is no CLI verb for the operation (dsh plugin forwards to pnpm), so the
// controller writes the file directly. The per-worker patch lock
// serializes the write with the config PUTs, while the operation busy
// gate keeps an install/remove operation from interleaving with a save.
// A running headless DSH process never mutates profile files, so there
// is no DSH-side lock competitor.
//
// Semantics mirror the DSH implementation, restricted to id-addressed
// overrides:
//
//	disable id: an override entry {id: <id>, disabled: true} is upserted
//	            at the end of the patch sequence (or flipped on an
//	            existing override for the same id);
//	enable id: the plugin's disable override is removed so the plugin's
//	           own default from the bundle layers applies again; an
//	           override that already carries disabled: false is a no-op.
//
// It returns (message, changed, exit): changed == false and exit == 0
// marks a no-op (the plugin already carries the requested state, the
// file is not written, and no apply-restart is needed); non-zero exit
// marks a failure that leaves the patch layer unchanged. The file is
// serialized with yaml.v3, so comments in a hand-edited cordis.patch.yml
// do not survive a round-trip; the file is machine-managed by design and
// the inventory endpoint exposes patchLayerRaw for inspection.
func (h *dshPluginHandler) togglePluginLayer(ctx context.Context, name string, eb dshPluginExecer, action, id string) (string, bool, int) {
	// Serialize with the config PUTs: all patch-layer writers do the same
	// read-modify-write of cordis.patch.yml, so they share this lock.
	lock := h.patchWriteLock(name)
	lock.Lock()
	defer lock.Unlock()

	// Read the current patch layer. The worker name must be set inside
	// the container (dshProfileDirShell's empty default would yield a
	// bogus path) and the profile directory must exist — a worker that
	// has never started DSH has no profile to toggle.
	readCmd := []string{"sh", "-c",
		`W=${AGENTTEAMS_WORKER_NAME:?AGENTTEAMS_WORKER_NAME unset}; ` +
			`D="${AGENTTEAMS_WORKER_HOME:-/root/agentteams-fs/agents/$W}/.dsh/profiles/headless"; ` +
			`[ -d "$D" ] || { echo "profile directory does not exist: $D"; exit 2; }; ` +
			`cat "$D/cordis.patch.yml" 2>/dev/null; exit 0`}
	stdout, stderr, exit, err := eb.Exec(ctx, name, readCmd, dshPluginsExecTimeout)
	if err != nil {
		return "worker exec failed: " + err.Error(), false, -1
	}
	combined := stdout
	if stderr != "" {
		combined = combined + "\n[stderr]\n" + stderr
	}
	if exit == 2 {
		return "profile not initialized: " + strings.TrimSpace(combined), false, 2
	}
	if exit != 0 {
		return "read patch layer failed (exit " + strconv.Itoa(exit) + "): " + strings.TrimSpace(combined), false, exit
	}

	patchRaw := strings.TrimSpace(stdout)
	var entries []map[string]interface{}
	if patchRaw != "" {
		if err := yaml.Unmarshal([]byte(patchRaw), &entries); err != nil {
			return "patch_layer_unreadable: " + err.Error(), false, -1
		}
	}

	// The loader's override lookup keeps the LAST id-matching entry that
	// is a plain mapping without an insert key (name-qualified overrides
	// are addressed by id only from this surface).
	idx := -1
	for i := len(entries) - 1; i >= 0; i-- {
		if _, isInsert := entries[i]["insert"]; isInsert {
			continue
		}
		if v, _ := entries[i]["id"].(string); v == id {
			idx = i
			break
		}
	}

	switch action {
	case "disable":
		if idx >= 0 && entries[idx]["disabled"] == true {
			return "no change: " + id + " already carries a disable override", false, 0
		}
		if idx >= 0 {
			entries[idx]["disabled"] = true
		} else {
			entries = append(entries, map[string]interface{}{"id": id, "disabled": true})
		}
	case "enable":
		if idx < 0 {
			return "no change: " + id + " has no override; the bundle-layer default already applies", false, 0
		}
		if entries[idx]["disabled"] != true {
			return "no change: " + id + " has no disable override to remove", false, 0
		}
		entries = append(entries[:idx], entries[idx+1:]...)
	}
	if entries == nil {
		entries = []map[string]interface{}{}
	}

	newYAML, err := yaml.Marshal(entries)
	if err != nil {
		return "patch layer marshal failed: " + err.Error(), false, -1
	}
	// The content only ever reaches $1 of the sh -c (printf %s does not
	// interpret its argument); the tmp + rename pair makes the write
	// atomic inside the container. id is allow-list validated, so
	// embedding it in the fixed echo text is safe.
	writeCmd := []string{"sh", "-c",
		`W=${AGENTTEAMS_WORKER_NAME:?AGENTTEAMS_WORKER_NAME unset}; ` +
			`D="${AGENTTEAMS_WORKER_HOME:-/root/agentteams-fs/agents/$W}/.dsh/profiles/headless"; ` +
			`printf '%s' "$1" > "$D/cordis.patch.yml.tmp" && mv "$D/cordis.patch.yml.tmp" "$D/cordis.patch.yml" && echo "cordis.patch.yml ` + action + ` applied for ` + id + `"`, "sh", string(newYAML)}
	stdout, stderr, exit, err = eb.Exec(ctx, name, writeCmd, dshPluginsExecTimeout)
	combined = stdout
	if stderr != "" {
		combined = combined + "\n[stderr]\n" + stderr
	}
	if err != nil {
		return "worker exec failed: " + err.Error() + "\n" + combined, false, -1
	}
	if exit != 0 {
		return "write patch layer failed (exit " + strconv.Itoa(exit) + "): " + combined, false, exit
	}
	// Persist the same document to OSS, the copy the worker entrypoint
	// restores at start; config PUTs use the same key and contract. The
	// container and OSS writes are sequential, not transactional: an OSS
	// failure leaves the container file changed and fails the operation
	// before the apply-restart.
	if h.store == nil {
		return "config store unavailable", false, -1
	}
	if err := h.store.PutObject(ctx, "agents/"+name+"/runtime/dsh/profile-patch.yml", newYAML); err != nil {
		return "persist patch layer failed: " + err.Error(), false, -1
	}
	return "cordis.patch.yml " + action + " applied for " + id + " (effective at the apply-restart)", true, 0
}

// markWorkerRunning mirrors the /restart lifecycle verb's declarative
// update so the reconciler keeps the restarted container alive.
func (h *dshPluginHandler) markWorkerRunning(ctx context.Context, name string) {
	var worker v1beta1.Worker
	if err := h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		return
	}
	running := "Running"
	worker.Spec.State = &running
	if err := h.client.Update(ctx, &worker); err != nil {
		return
	}
	_ = h.client.Get(ctx, client.ObjectKey{Name: name, Namespace: h.namespace}, &worker)
	worker.Status.Phase = "Running"
	worker.Status.Message = ""
	_ = h.client.Status().Update(ctx, &worker)
}

func (h *dshPluginHandler) finishTask(taskID, state string, exitCode int, output string, restarted bool) {
	h.tasksMu.Lock()
	defer h.tasksMu.Unlock()
	t := h.tasks[taskID]
	if t == nil {
		return
	}
	t.state = state
	t.exitCode = exitCode
	if output != "" {
		t.output = output
	}
	t.restarted = restarted
	t.finishedAt = time.Now()
}

// GetOperation serves GET /api/v1/workers/{name}/dsh-plugins/operations/{task_id}.
func (h *dshPluginHandler) GetOperation(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || !workerNamePattern.MatchString(name) {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required and must be a valid DNS label")
		return
	}
	// The task lookup is per-worker: a task id from another worker is 404
	// (anti-probing, same discipline as the coding-CLI surface).
	h.tasksMu.Lock()
	t := h.tasks[r.PathValue("task_id")]
	h.tasksMu.Unlock()
	if t == nil || t.worker != name {
		httputil.WriteError(w, http.StatusNotFound, "operation task not found")
		return
	}
	// Enforce the same scope as the other routes once the task is known,
	// so a task id does not leak another worker's state to a scoped
	// caller.
	if _, _, ok := h.dshPluginScope(w, r, name); !ok {
		return
	}
	writeDshPluginsJSON(w, http.StatusOK, map[string]interface{}{
		"task_id":    r.PathValue("task_id"),
		"worker":     t.worker,
		"action":     t.action,
		"arg":        t.arg,
		"state":      t.state,
		"exitCode":   t.exitCode,
		"output":     t.output,
		"restarted":  t.restarted,
		"finishedAt": t.finishedAt.UTC().Format(time.RFC3339),
	})
}

// detectedWorkerBackend exposes the detected backend (which carries
// Status) for the ensure-started step. Nil when unavailable.
func (h *dshPluginHandler) detectedWorkerBackend(ctx context.Context) backend.WorkerBackend {
	eb, err := h.execBackend(ctx, "")
	if err != nil || eb == nil {
		return nil
	}
	if wb, ok := eb.(backend.WorkerBackend); ok {
		return wb
	}
	return nil
}

func (h *dshPluginHandler) pruneTasksLocked() {
	now := time.Now()
	if now.Sub(h.lastPrune) < time.Minute {
		return
	}
	h.lastPrune = now
	for id, t := range h.tasks {
		if (t.state == "done" || t.state == "failed") && now.Sub(t.finishedAt) > dshPluginsTaskTTL {
			delete(h.tasks, id)
		}
	}
}

// auditDshPluginsWrite records the mutation in the audit log.
func (h *dshPluginHandler) auditDshPluginsWrite(ctx context.Context, worker, action, arg string, caller *authpkg.CallerIdentity) {
	if h.audit == nil || caller == nil {
		return
	}
	h.audit.Record(ctx, audit.Event{
		Who:    caller.Username,
		Role:   caller.Role,
		Target: worker + "/dsh-plugins/" + action + "/" + arg,
		Action: "dsh_plugin_" + action,
	})
}

func newDshPluginTaskID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("t%d", time.Now().UnixNano())
	}
	return base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
}

func readDshPluginsBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<10+1))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "read request body: "+err.Error())
		return nil, false
	}
	if len(body) > 16<<10 {
		httputil.WriteError(w, http.StatusBadRequest, "request body too large")
		return nil, false
	}
	return body, true
}

func writeDshPluginsJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
