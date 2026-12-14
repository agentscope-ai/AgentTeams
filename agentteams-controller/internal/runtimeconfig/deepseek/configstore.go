// Package deepseek carries the configuration surface and the controller-side
// write plane for the deepseek-harness (DSH) headless runtime.
//
// Per the 2026-12-01 runtime-line decision and the DSH 0.2.x upgrade spec
// ("QwenPaw-style configuration plane"), a DSH headless worker exposes no
// console and no worker-side config API: the controller's MemberRuntimeConfig
// projection (agents/<worker>/runtime/runtime.yaml) is the single
// configuration authority, and the harness re-reads it every turn. The
// controller therefore never dials the worker (no exec, no RPC): the
// ConfigManager reads and writes that object in shared storage, with sha256
// revision locking, pre-write snapshots and rollback.
//
// Writable keys (the whole declared surface):
//
//	model.model   -> desired.model.model       (worker model field)
//	model.baseUrl -> desired.model.gatewayUrl  (next-turn)
//
// The worker image mirrors agents/<worker>/runtime/ from shared storage once,
// in its entrypoint, and the Matrix bridge then re-pulls runtime.yaml from
// shared storage per turn (refresh_runtime_config) and spawns a fresh DSH
// process per turn. The declared v9 surface fields are therefore consumed on
// the next turn; only fields declared with Applies: restart are reported as
// pendingRestart by the write plane.
//
// Keys that earlier surface versions declared but the worker image never
// reads (model.provider, runtime.*, plugins.*, mcp.servers, sessions.*) are
// no longer declared: they are rejected as unknown fields instead of being
// offered as controls that silently do nothing.
//
// Credentials never enter this plane: the document carries only the env
// variable name (credentials.gatewayKeyEnv), never a key value.
package deepseek

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/runtimeconfig"
	"sigs.k8s.io/yaml"
)

const runtimeID = "deepseek-harness"

// Writable and declared surface keys.
const (
	KeyModelModel     = "model.model"
	KeyModelBaseURL   = "model.baseUrl"
	KeyModelMaxTokens = "model.maxTokens"
	KeyModelWire      = "model.wire"

	// v5 runtime-native prompt overlay (desired.inlineConfig.*).
	KeyPromptIdentity = "prompt.identity"
	KeyPromptSoul     = "prompt.soul"
	KeyPromptAgents   = "prompt.agents"

	// v6 heartbeat toggle.
	KeyHeartbeatEnabled = "heartbeat.enabled"

	// v8 assigned MCP servers (the adapter registers streamable-HTTP servers
	// from desired.mcpServers at worker start).
	KeyMCPServers = "mcp.servers"

	// v9 enabled skill names; the image installs the assigned skills into the
	// profile at worker start (prepare-skills.js reads desired.skills).
	KeySkills = "skills"

	// v10 turn timeout: the Matrix bridge kills a hung agent turn after this
	// many seconds. It only enforces a timeout when
	// AGENTTEAMS_DSH_TASK_TIMEOUT_SECONDS is set, so the controller mirrors this
	// value onto the Worker env (member_config.go).
	KeyRuntimeTurnTimeoutSeconds = "runtime.turnTimeoutSeconds"
)

// ConfigManager reads and writes a DSH worker's runtime.yaml projection in
// shared storage. It implements runtimeconfig.Manager.
type ConfigManager struct {
	adapter *Adapter
	store   runtimeconfig.KeyStore

	validator runtimeconfig.ChangeValidator

	locks struct {
		sync.Mutex
		workers map[string]*mutationLock
	}
}

type mutationLock struct {
	sync.Mutex
	users int
}

// NewConfigManager returns the write-plane manager for the deepseek-harness
// runtime. Unlike the openclaw/hermes file planes no ExecBackend is needed:
// the document lives in shared storage under the controller's own prefix.
func NewConfigManager(adapter *Adapter, store runtimeconfig.KeyStore) *ConfigManager {
	return &ConfigManager{
		adapter: adapter,
		store:   store,
		locks: struct {
			sync.Mutex
			workers map[string]*mutationLock
		}{workers: make(map[string]*mutationLock)},
	}
}

// SetChangeValidator installs the policy hook invoked inside the mutation
// lock with the exact current and next documents (the server binds the
// model-access policy here for writes and rollbacks).
func (m *ConfigManager) SetChangeValidator(v runtimeconfig.ChangeValidator) { m.validator = v }

// Runtime implements runtimeconfig.Manager.
func (m *ConfigManager) Runtime() string { return runtimeID }

// lockWorker serializes mutations of one worker's document across managers
// in this process (same pattern as the openclaw file plane).
func (m *ConfigManager) lockWorker(worker string) func() {
	m.locks.Lock()
	lock := m.locks.workers[worker]
	if lock == nil {
		lock = &mutationLock{}
		m.locks.workers[worker] = lock
	}
	lock.users++
	m.locks.Unlock()
	lock.Lock()
	return func() {
		lock.Unlock()
		m.locks.Lock()
		lock.users--
		if lock.users == 0 {
			delete(m.locks.workers, worker)
		}
		m.locks.Unlock()
	}
}

func objectKey(worker string) string { return "agents/" + worker + "/runtime/runtime.yaml" }

// snapshotKey is the pre-write snapshot location; the rev of the bytes
// stored there is the rollback token.
func snapshotKey(worker, rev string) string {
	return "agents/" + worker + "/config/previous/" + rev + ".yaml"
}

// revOf is the optimistic-lock token: sha256 of the exact object bytes.
func revOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

var revPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidRev reports whether rev is a well-formed optimistic-lock token
// (64-char lowercase sha256 hex).
func ValidRev(rev string) bool { return revPattern.MatchString(rev) }

// readObject fetches the projection and verifies its identity the way the
// deployer plane does (apiVersion, kind, runtime binding, storage prefix).
func (m *ConfigManager) readObject(ctx context.Context, worker string) ([]byte, map[string]any, error) {
	raw, err := m.store.GetObject(ctx, objectKey(worker))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, &runtimeconfig.ConfigFileMissingError{Worker: worker}
		}
		return nil, nil, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", objectKey(worker), err)
	}
	if !identityOK(doc, worker) {
		return nil, nil, fmt.Errorf("worker %s runtime configuration identity unavailable", worker)
	}
	return raw, doc, nil
}

// identityOK mirrors the deployer-side identity checks for the
// MemberRuntimeConfig object.
func identityOK(doc map[string]any, worker string) bool {
	if doc["apiVersion"] != "agentteams.io/v1beta1" || doc["kind"] != "MemberRuntimeConfig" {
		return false
	}
	member, _ := doc["member"].(map[string]any)
	storage, _ := doc["storage"].(map[string]any)
	return member != nil && member["runtimeName"] == worker && member["runtime"] == runtimeID &&
		storage != nil && storage["memberPrefix"] == "agents/"+worker
}

// Read implements runtimeconfig.Manager.
func (m *ConfigManager) Read(ctx context.Context, worker string) (runtimeconfig.ConfigState, error) {
	raw, doc, err := m.readObject(ctx, worker)
	if err != nil {
		return runtimeconfig.ConfigState{}, err
	}
	state := runtimeconfig.ConfigState{
		Runtime: runtimeID,
		Rev:     revOf(raw),
		Values:  projectValues(doc),
		// The object is controller-owned and this plane is its regular
		// writer: the bytes on storage are what the controller last
		// published, so the weak read-back verdict is "applied".
		Applied: runtimeconfig.StateApplied,
	}
	return state, nil
}

// Write implements runtimeconfig.Manager.
func (m *ConfigManager) Write(ctx context.Context, worker string, patch map[string]any, ifRev string) (runtimeconfig.WriteResult, error) {
	if patch == nil || len(patch) == 0 {
		return runtimeconfig.WriteResult{}, &runtimeconfig.ValidationError{Key: "patch", Err: errors.New("the patch object must not be empty")}
	}
	release := m.lockWorker(worker)
	defer release()

	raw, current, err := m.readObject(ctx, worker)
	if err != nil {
		return runtimeconfig.WriteResult{}, err
	}
	currentRev := revOf(raw)
	if ifRev != "" && ifRev != currentRev {
		return runtimeconfig.WriteResult{}, &runtimeconfig.StaleRevisionError{Current: currentRev, Expected: ifRev}
	}

	surface := m.adapter.Surface()
	leaves := collectLeaves(surface, "", patch)
	var unknown []string
	for _, leaf := range leaves {
		if _, declared := surface.Field(leaf.key); !declared {
			unknown = append(unknown, leaf.key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return runtimeconfig.WriteResult{}, &runtimeconfig.UnknownFieldsError{Fields: unknown}
	}

	next := cloneDocument(current)
	var unsupported []runtimeconfig.UnsupportedKey
	var writtenKeys []string
	for _, leaf := range leaves {
		applied, reason, err := applyKey(next, leaf.key, leaf.value)
		if err != nil {
			return runtimeconfig.WriteResult{}, &runtimeconfig.ValidationError{Key: leaf.key, Err: err}
		}
		if applied {
			writtenKeys = append(writtenKeys, leaf.key)
			continue
		}
		unsupported = append(unsupported, runtimeconfig.UnsupportedKey{Key: leaf.key, Reason: reason})
	}
	if len(writtenKeys) == 0 {
		if len(unsupported) == 0 {
			return runtimeconfig.WriteResult{}, &runtimeconfig.ValidationError{Key: "patch", Err: errors.New("no changes to apply")}
		}
		sort.Slice(unsupported, func(i, j int) bool { return unsupported[i].Key < unsupported[j].Key })
		return runtimeconfig.WriteResult{}, &runtimeconfig.NoWritableKeysError{Unsupported: unsupported}
	}

	if m.validator != nil {
		if err := m.validator(ctx, current, next); err != nil {
			return runtimeconfig.WriteResult{}, err
		}
	}

	refreshGeneration(current, next)
	payload, err := yaml.Marshal(next)
	if err != nil {
		return runtimeconfig.WriteResult{}, fmt.Errorf("marshal runtime configuration: %w", err)
	}

	// Pre-write snapshot first: the rollback token is the pre-write rev.
	snapKey := snapshotKey(worker, currentRev)
	if err := m.store.PutObject(ctx, snapKey, raw); err != nil {
		return runtimeconfig.WriteResult{}, fmt.Errorf("snapshot pre-write configuration: %w", err)
	}
	if err := m.store.PutObject(ctx, objectKey(worker), payload); err != nil {
		return runtimeconfig.WriteResult{}, fmt.Errorf("write runtime configuration: %w", err)
	}
	back, err := m.store.GetObject(ctx, objectKey(worker))
	if err != nil || !bytes.Equal(back, payload) {
		return runtimeconfig.WriteResult{}, fmt.Errorf("read-back verification failed after writing %s: %v", objectKey(worker), err)
	}
	sort.Slice(unsupported, func(i, j int) bool { return unsupported[i].Key < unsupported[j].Key })
	return runtimeconfig.WriteResult{
		Runtime:        runtimeID,
		Rev:            revOf(payload),
		Applied:        runtimeconfig.StateApplied,
		Snapshot:       snapKey,
		Unsupported:    unsupported,
		PendingRestart: pendingRestartKeys(surface, writtenKeys),
	}, nil
}

// Rollback implements runtimeconfig.Manager: restore the pre-write snapshot
// taken for rev.
func (m *ConfigManager) Rollback(ctx context.Context, worker, rev string) (runtimeconfig.WriteResult, error) {
	if !ValidRev(rev) {
		return runtimeconfig.WriteResult{}, &runtimeconfig.ValidationError{Key: "rev", Err: errors.New("rev must be a 64-char sha256 hex string")}
	}
	release := m.lockWorker(worker)
	defer release()

	snapRaw, err := m.store.GetObject(ctx, snapshotKey(worker, rev))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return runtimeconfig.WriteResult{}, &runtimeconfig.ValidationError{Key: "rev", Err: fmt.Errorf("no pre-write snapshot for rev %s", rev)}
		}
		return runtimeconfig.WriteResult{}, err
	}
	var restored map[string]any
	if err := yaml.Unmarshal(snapRaw, &restored); err != nil || !identityOK(restored, worker) {
		return runtimeconfig.WriteResult{}, fmt.Errorf("pre-write snapshot for rev %s is corrupt", rev)
	}

	currentRaw, currentDoc, err := m.readObject(ctx, worker)
	if err != nil {
		return runtimeconfig.WriteResult{}, err
	}
	if m.validator != nil {
		if err := m.validator(ctx, currentDoc, restored); err != nil {
			return runtimeconfig.WriteResult{}, err
		}
	}
	refreshGeneration(currentDoc, restored)
	payload, err := yaml.Marshal(restored)
	if err != nil {
		return runtimeconfig.WriteResult{}, fmt.Errorf("marshal restored runtime configuration: %w", err)
	}

	// Snapshot the current state first so the restore itself is reversible.
	currentRev := revOf(currentRaw)
	newSnapKey := snapshotKey(worker, currentRev)
	if err := m.store.PutObject(ctx, newSnapKey, currentRaw); err != nil {
		return runtimeconfig.WriteResult{}, fmt.Errorf("snapshot pre-rollback configuration: %w", err)
	}
	if err := m.store.PutObject(ctx, objectKey(worker), payload); err != nil {
		return runtimeconfig.WriteResult{}, fmt.Errorf("write restored runtime configuration: %w", err)
	}
	back, err := m.store.GetObject(ctx, objectKey(worker))
	if err != nil || !bytes.Equal(back, payload) {
		return runtimeconfig.WriteResult{}, fmt.Errorf("read-back verification failed after rollback: %v", err)
	}
	return runtimeconfig.WriteResult{
		Runtime:        runtimeID,
		Rev:            revOf(payload),
		Applied:        runtimeconfig.StateApplied,
		Snapshot:       newSnapKey,
		PendingRestart: pendingRestartKeys(m.adapter.Surface(), changedKeys(m.adapter.Surface(), currentDoc, restored)),
	}, nil
}

type patchLeaf struct {
	key   string
	value any
}

// collectLeaves walks the submitted patch to its concrete leaves. A value
// under a key DECLARED on the surface stays atomic — one leaf at that key,
// never decomposed — so object fields such as mcp.servers are always
// written whole. Undeclared object values are descended into, which makes
// the nested client shape ({"model": {"model": "x"}}) and the flat shape
// ({"model.model": "x"}) yield the same leaf model.model = "x". Empty
// objects contribute no leaves.
func collectLeaves(surface runtimeconfig.Surface, prefix string, doc map[string]any) []patchLeaf {
	var out []patchLeaf
	for k, v := range doc {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		if _, declared := surface.Field(key); declared {
			out = append(out, patchLeaf{key: key, value: v})
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			out = append(out, collectLeaves(surface, key, sub)...)
			continue
		}
		out = append(out, patchLeaf{key: key, value: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

// applyKey merges one submitted key into the document. For declared but
// non-writable keys it returns the UnsupportedKey reason instead; nothing is
// guessed.
func applyKey(doc map[string]any, key string, value any) (bool, string, error) {
	switch key {
	case KeyModelModel:
		s, ok := value.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return false, "", fmt.Errorf("must be a non-empty string")
		}
		setPath(doc, "desired.model.model", s)
		return true, "", nil
	case KeyModelBaseURL:
		s, ok := value.(string)
		if !ok {
			return false, "", fmt.Errorf("must be a string (an empty string clears the override)")
		}
		s = strings.TrimSpace(s)
		if s == "" {
			deletePath(doc, "desired.model.gatewayUrl")
			return true, "", nil
		}
		parsed, err := runtimeconfig.ParseGatewayURL(s)
		if err != nil {
			return false, "", err
		}
		// The worker sends its Controller-issued gateway key to this endpoint,
		// so the escape hatch may change the path, never the origin of the
		// gateway the Controller resolved for the member. Moving to another
		// gateway host is a provider-route change (unified model selector).
		if current, ok := stringAt(doc, "desired", "model", "gatewayUrl"); ok && strings.TrimSpace(current) != "" {
			if cur, curErr := runtimeconfig.ParseGatewayURL(current); curErr == nil && !runtimeconfig.SameGatewayOrigin(cur, parsed) {
				return false, "", fmt.Errorf("must share the current gateway origin %s; change the model provider in the unified model selector to change gateways", runtimeconfig.GatewayOrigin(cur))
			}
		}
		setPath(doc, "desired.model.gatewayUrl", s)
		return true, "", nil
	case KeyModelMaxTokens:
		return applyRuntimeLimit(doc, "desired.model.maxTokens", value, 1, 131072)
	case KeyModelWire:
		s, ok := value.(string)
		if !ok {
			return false, "", fmt.Errorf("must be a string")
		}
		s = normalizeModelWire(s)
		setPath(doc, "desired.model.wire", s)
		return true, "", nil
	case KeyPromptIdentity, KeyPromptSoul, KeyPromptAgents:
		s, ok := value.(string)
		if !ok {
			return false, "", fmt.Errorf("must be a string (empty clears the overlay entry)")
		}
		setPath(doc, "desired.inlineConfig."+strings.TrimPrefix(key, "prompt."), strings.TrimSpace(s))
		return true, "", nil
	case KeyHeartbeatEnabled:
		b, ok := value.(bool)
		if !ok {
			return false, "", fmt.Errorf("must be a boolean")
		}
		setPath(doc, "desired.heartbeat.enabled", b)
		setPath(doc, "desired.autonomousChecks.enabled", b)
		return true, "", nil
	case KeyMCPServers:
		servers, err := mcpServersFromValue(value)
		if err != nil {
			return false, "", err
		}
		setPath(doc, "desired.mcpServers", servers)
		return true, "", nil
	case KeySkills:
		names, err := skillNamesFromValue(value)
		if err != nil {
			return false, "", err
		}
		setPath(doc, "desired.skills", names)
		return true, "", nil
	case KeyRuntimeTurnTimeoutSeconds:
		return applyRuntimeLimit(doc, "desired.runtime.turnTimeoutSeconds", value, 60, 86400)
	default:
		return false, "not part of the controller's runtime.yaml projection for this runtime (worker-internal)", nil
	}
}

// projectValues maps the document's desired fields onto the surface's
// nested values document. Surface field keys are dotted paths, so the
// values map mirrors the document's nesting (values.model.model,
// values.mcp.servers) — the same contract the openclaw plane and the
// workbench's resolvePath expect.
func projectValues(doc map[string]any) map[string]any {
	values := map[string]any{}
	desired, _ := doc["desired"].(map[string]any)
	if desired == nil {
		return values
	}
	model := map[string]any{}
	if m, ok := desired["model"].(map[string]any); ok {
		if v, ok := m["model"].(string); ok && v != "" {
			model["model"] = v
		}
		if v, ok := m["gatewayUrl"].(string); ok && v != "" {
			model["baseUrl"] = v
		}
		if v, ok := m["maxTokens"]; ok {
			model["maxTokens"] = v
		}
		if v, ok := m["wire"].(string); ok && v != "" {
			model["wire"] = normalizeModelWire(v)
		}
	}
	if len(model) > 0 {
		values["model"] = model
	}
	if hb, ok := desired["heartbeat"].(map[string]any); ok {
		field := map[string]any{}
		if v, ok := hb["enabled"].(bool); ok {
			field["enabled"] = v
		}
		if v, ok := hb["every"].(string); ok && v != "" {
			field["every"] = v
		}
		if len(field) > 0 {
			values["heartbeat"] = field
		}
	}
	// v5: surface id prompt -> document path desired.inlineConfig (identity/
	// soul/agents). Empty strings are omitted so the panel shows them cleared.
	if inline, ok := desired["inlineConfig"].(map[string]any); ok {
		prompt := map[string]any{}
		for _, field := range []string{"identity", "soul", "agents"} {
			if v, ok := inline[field].(string); ok && v != "" {
				prompt[field] = v
			}
		}
		if len(prompt) > 0 {
			values["prompt"] = prompt
		}
	}
	// v8: assigned MCP servers, keyed by name for the object editor. Entries the
	// adapter would reject (missing name/url) are skipped, matching the surface
	// object shape.
	if servers, ok := desired["mcpServers"].([]any); ok {
		mcp := map[string]any{}
		for _, item := range servers {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := entry["name"].(string)
			rawURL, _ := entry["url"].(string)
			if strings.TrimSpace(name) == "" || strings.TrimSpace(rawURL) == "" {
				continue
			}
			mcp[name] = map[string]any{"url": rawURL}
		}
		values["mcp"] = map[string]any{"servers": mcp}
	}
	if skills, ok := desired["skills"].([]any); ok {
		names := make([]any, 0, len(skills))
		for _, item := range skills {
			if name, ok := item.(string); ok && strings.TrimSpace(name) != "" {
				names = append(names, name)
			}
		}
		values["skills"] = names
	}
	// v10: turn timeout, read back for the runtime panel and the Worker env
	// mirror in member_config.go.
	if runtimeCfg, ok := desired["runtime"].(map[string]any); ok {
		if n, ok := runtimeCfg["turnTimeoutSeconds"]; ok {
			values["runtime"] = map[string]any{"turnTimeoutSeconds": n}
		}
	}
	return values
}

var skillNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][A-Za-z0-9_.-]*$`)

// skillNamesFromValue validates the enabled-skill list. The image installs each
// name from the worker's assigned skill directory at start; invalid names would
// only produce startup warnings, so reject them at the write surface instead.
func skillNamesFromValue(value any) ([]any, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, errors.New("skills must be a list of names")
	}
	if len(items) > 50 {
		return nil, errors.New("at most 50 skills can be enabled")
	}
	seen := make(map[string]struct{}, len(items))
	names := make([]any, 0, len(items))
	for _, item := range items {
		name, ok := item.(string)
		if !ok {
			return nil, errors.New("skill names must be strings")
		}
		name = strings.TrimSpace(name)
		if name == "" || len(name) > 64 || !skillNamePattern.MatchString(name) {
			return nil, fmt.Errorf("invalid skill name %q", name)
		}
		if _, exists := seen[name]; exists {
			return nil, fmt.Errorf("duplicate skill name %q", name)
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names, nil
}

// mcpServersFromValue validates the surface object/list form and returns the
// desired.mcpServers list. The DSH adapter registers streamable-HTTP servers
// only, so entries are limited to a name and an absolute http(s) URL (no
// credentials, no reserved teamharness name); a bad write must fail here
// instead of breaking worker startup.
func mcpServersFromValue(value any) ([]any, error) {
	var pairs [][2]any
	switch v := value.(type) {
	case map[string]any:
		names := make([]string, 0, len(v))
		for name := range v {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			entry, ok := v[name].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("MCP server %q must be an object", name)
			}
			pairs = append(pairs, [2]any{name, entry})
		}
	case []any:
		for _, item := range v {
			entry, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("mcp.servers list entries must be objects")
			}
			name, _ := entry["name"].(string)
			if strings.TrimSpace(name) == "" {
				return nil, errors.New("MCP server entries require a name")
			}
			pairs = append(pairs, [2]any{name, entry})
		}
	default:
		return nil, errors.New("mcp.servers must be an object (or list) of server entries")
	}
	out := make([]any, 0, len(pairs))
	for _, pair := range pairs {
		name := strings.TrimSpace(pair[0].(string))
		if name == "" {
			return nil, errors.New("MCP server names must be non-empty")
		}
		if name == "teamharness" {
			return nil, fmt.Errorf("MCP server name %q is reserved", name)
		}
		entry := pair[1].(map[string]any)
		for key := range entry {
			if key != "url" && key != "name" {
				return nil, fmt.Errorf("MCP server %q has unsupported field %q", name, key)
			}
		}
		rawURL, _ := entry["url"].(string)
		parsed, err := url.Parse(strings.TrimSpace(rawURL))
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, fmt.Errorf("MCP server %q requires an absolute http(s) url", name)
		}
		if parsed.User != nil {
			return nil, fmt.Errorf("MCP server %q url must not embed credentials", name)
		}
		out = append(out, map[string]any{"name": name, "url": parsed.String()})
	}
	return out, nil
}

// applyRuntimeLimit validates an integer runtime limit against its bounds and
// stores it at path. JSON decodes numbers as float64; YAML reads ints.
func applyRuntimeLimit(doc map[string]any, path string, value any, minimum, maximum int) (bool, string, error) {
	number, ok := numericValue(value)
	if !ok {
		return false, "", fmt.Errorf("must be an integer")
	}
	if number < minimum || number > maximum {
		return false, "", fmt.Errorf("must be between %d and %d", minimum, maximum)
	}
	setPath(doc, path, number)
	return true, "", nil
}

// numericValue accepts the JSON decoder's float64 and the YAML reader's int.
func numericValue(value any) (int, bool) {
	switch v := value.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if v != math.Trunc(v) {
			return 0, false
		}
		return int(v), true
	default:
		return 0, false
	}
}

// setPath assigns value at the dot-separated path inside doc, creating
// intermediate maps as needed.
func setPath(doc map[string]any, path string, value any) {
	segs := strings.Split(path, ".")
	cur := doc
	for _, seg := range segs[:len(segs)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[seg] = next
		}
		cur = next
	}
	cur[segs[len(segs)-1]] = value
}

// deletePath removes the value at the dot-separated path. Missing
// intermediate maps are ignored (the field is already absent).
func deletePath(doc map[string]any, path string) {
	segs := strings.Split(path, ".")
	cur := doc
	for _, seg := range segs[:len(segs)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			return
		}
		cur = next
	}
	delete(cur, segs[len(segs)-1])
}

// stringAt resolves a string at a path inside the raw document.
func stringAt(doc map[string]any, path ...string) (string, bool) {
	var cur any = doc
	for _, seg := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		cur, ok = m[seg]
		if !ok {
			return "", false
		}
	}
	value, ok := cur.(string)
	return value, ok
}

// refreshGeneration bumps metadata.generation only when the effective
// content (metadata excluded) actually changed, and stamps updatedAt —
// the same semantics as the deployer plane's preserveRuntimeConfigGeneration.
func refreshGeneration(current, next map[string]any) {
	oldMeta := map[string]any{}
	if m0, ok := current["metadata"].(map[string]any); ok {
		for k, v := range m0 {
			oldMeta[k] = v
		}
	}
	newMeta := map[string]any{}
	if m1, ok := next["metadata"].(map[string]any); ok {
		for k, v := range m1 {
			newMeta[k] = v
		}
	}
	old := cloneDocument(current)
	nextCopy := cloneDocument(next)
	old["metadata"] = map[string]any{}
	nextCopy["metadata"] = map[string]any{}
	a, errA := yaml.Marshal(old)
	b, errB := yaml.Marshal(nextCopy)
	changed := errA != nil || errB != nil || !bytes.Equal(a, b)
	gen := int64(-1)
	if g, ok := oldMeta["generation"].(float64); ok {
		gen = int64(g)
	} else if g, ok := oldMeta["generation"].(int64); ok {
		gen = g
	}
	if changed && gen >= 0 {
		newMeta["generation"] = gen + 1
	}
	newMeta["updatedAt"] = time.Now().UTC().Format(time.RFC3339)
	next["metadata"] = newMeta
}

// cloneDocument deep-copies the parsed document map (JSON-style values
// only: maps, slices, strings, bools, floats).
func cloneDocument(doc map[string]any) map[string]any {
	out := make(map[string]any, len(doc))
	for k, v := range doc {
		out[k] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = cloneValue(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = cloneValue(val)
		}
		return out
	default:
		return v
	}
}

// restartKeys normalizes a written-key list into the pendingRestart
// contract: sorted, de-duplicated, never nil.
func restartKeys(keys []string) []string {
	out := make([]string, 0, len(keys))
	seen := map[string]bool{}
	for _, k := range keys {
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// pendingRestartKeys keeps only written/changed keys whose declared apply
// kind is restart. A next-turn field is consumed by the bridge's next turn
// (or the next DSH process), so reporting it as pendingRestart would ask the
// user to restart for no reason.
func pendingRestartKeys(surface runtimeconfig.Surface, keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if field, ok := surface.Field(key); ok && field.Applies == runtimeconfig.AppliesRestart {
			out = append(out, key)
		}
	}
	return restartKeys(out)
}

// changedKeys lists the declared surface keys whose projected value differs
// between two documents (rollback reports what the restore will change).
func changedKeys(surface runtimeconfig.Surface, before, after map[string]any) []string {
	bv, av := projectValues(before), projectValues(after)
	var out []string
	for _, key := range surface.Keys() {
		if !reflect.DeepEqual(valueAt(bv, key), valueAt(av, key)) {
			out = append(out, key)
		}
	}
	return restartKeys(out)
}

// valueAt resolves a dotted key inside a projected values document.
func valueAt(values map[string]any, key string) any {
	var cur any = values
	for _, seg := range strings.Split(key, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = m[seg]
		if !ok {
			return nil
		}
	}
	return cur
}

// normalizeModelWire maps legacy persisted surface values to the canonical
// DSH model API families consumed by the adapter patch. Legacy values are
// accepted on write so old clients cannot brick a config; reads also project
// the canonical value.
func normalizeModelWire(raw string) string {
	switch strings.TrimSpace(raw) {
	case "openai-responses":
		return "openai-responses"
	case "", "openai-completions", "agentteams-gateway", "deepseek-official":
		return "openai-completions"
	default:
		return "openai-completions"
	}
}
