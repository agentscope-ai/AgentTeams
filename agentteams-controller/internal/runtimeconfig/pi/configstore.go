// Package pi carries the configuration surface and the controller-side
// write plane for the Pi harness runtime.
//
// Per the 2026-12-01 runtime-line decision and the DSH 0.2.x upgrade spec
// ("QwenPaw-style configuration plane"), a Pi headless worker exposes no
// console and no worker-side config API: the controller's MemberRuntimeConfig
// projection (agents/<worker>/runtime/runtime.yaml) is the single
// configuration authority; the worker entrypoint reads it once per container
// start and materialises the Pi files. The controller therefore never dials
// the worker (no exec, no RPC): the ConfigManager reads and writes that object
// in shared storage, with sha256 revision locking, pre-write snapshots and
// rollback.
//
// Writable keys (fields of the controller projection, surface v8):
//
//	model.baseUrl, model.wire, model.maxTokens, model.contextWindow, model.reasoning
//	settings.*    -> desired.pi.settings (Pi 1.7.0 settings.json native keys)
//	mcp.servers   -> desired.mcpServers  (Pi 1.7.0 mcp.json)
//	runtime.*     -> desired.pi limits / package operation timeout
//
// Every field is materialised by the worker entrypoint at container start
// (scripts/pi_agent_config.py) and therefore applies on restart.
//
// Declared but not writable by contract (reported as UnsupportedKey, never
// guessed):
//
//	model.provider — managed members are always projected with the gateway
//	provider id agentteams-gateway; the AI route resolves the provider
//	separately (Worker spec.modelProvider).
//	sessions.* — worker-internal concerns that are not part of the
//	controller's runtime.yaml projection.
//	plugins.* — owned by the headless plugin-management plane (the
//	package.json file plane), not by runtime.yaml.
//
// Credentials never enter this plane: the document carries only the env
// variable name (credentials.gatewayKeyEnv), never a key value.
package pi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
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

const runtimeID = "pi"

// Writable and declared surface keys.
const (
	KeyModelProvider = "model.provider"
	KeyModelModel    = "model.model"
	KeyModelBaseURL  = "model.baseUrl"
	KeyModelWire     = "model.wire"

	// v8 model capability metadata written into models.json. input and the
	// default contextWindow come from the controller model catalog; the
	// surface may override the output budget, context window and the
	// reasoning capability advertised to Pi.
	KeyModelMaxTokens     = "model.maxTokens"
	KeyModelContextWindow = "model.contextWindow"
	KeyModelReasoning     = "model.reasoning"

	// v8 user-level settings.json (Pi 1.7.0 native key names).
	KeySettingsDefaultTools                 = "settings.defaultTools"
	KeySettingsDefaultThinkingLevel         = "settings.defaultThinkingLevel"
	KeySettingsCompactionEnabled            = "settings.compaction.enabled"
	KeySettingsCompactionReserveTokens      = "settings.compaction.reserveTokens"
	KeySettingsCompactionKeepRecentTokens   = "settings.compaction.keepRecentTokens"
	KeySettingsRetryEnabled                 = "settings.retry.enabled"
	KeySettingsRetryMaxRetries              = "settings.retry.maxRetries"
	KeySettingsRetryBaseDelayMs             = "settings.retry.baseDelayMs"
	KeySettingsRetryMaxAgentDelayMs         = "settings.retry.maxAgentDelayMs"
	KeySettingsRetryProviderMaxRetryDelayMs = "settings.retry.provider.maxRetryDelayMs"
	KeySettingsBranchSummaryReserveTokens   = "settings.branchSummary.reserveTokens"
	KeySettingsBranchSummarySkipPrompt      = "settings.branchSummary.skipPrompt"
	KeySettingsCodemodeMode                 = "settings.codemode.mode"
	KeySettingsCodemodeInlineBudget         = "settings.codemode.inlineBudget"
	KeySettingsEnableSkillCommands          = "settings.enableSkillCommands"
	KeySettingsSteeringMode                 = "settings.steeringMode"
	KeySettingsFollowUpMode                 = "settings.followUpMode"

	// v8 assigned MCP servers (desired.mcpServers -> .pi/mcp.json).
	KeyMCPServers = "mcp.servers"

	// v6 runtime limits consumed by the Matrix bridge at worker start.
	KeyRuntimeMaxRoomProcesses      = "runtime.maxRoomProcesses"
	KeyRuntimeIdleReapMinutes       = "runtime.idleReapMinutes"
	KeyRuntimeTurnTimeoutSeconds    = "runtime.turnTimeoutSeconds"
	KeyRuntimeMirrorIntervalSeconds = "runtime.mirrorIntervalSeconds"
	// v8 package operation timeout consumed by the bridge from its env.
	KeyRuntimePackageOpTimeoutSeconds = "runtime.packageOpTimeoutSeconds"
)

// ConfigManager reads and writes a Pi worker's runtime.yaml projection in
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

// NewConfigManager returns the write-plane manager for the pi runtime. Unlike the openclaw/hermes file planes no ExecBackend is needed:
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

// Pi mcp.json accepts server names containing only letters, digits, "_" and
// "-" (names differing only by "-" vs "_" collide at runtime).
var mcpServerNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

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

// applyRuntimeLimit writes one integer runtime limit under desired.pi with a
// bounded range; the bridge applies it over the environment default at start.
func applyRuntimeLimit(doc map[string]any, path string, value any, minimum, maximum int) (bool, string, error) {
	number, ok := numericValue(value)
	if !ok {
		return false, "", fmt.Errorf("must be an integer")
	}
	if number < minimum || number > maximum {
		return false, "", fmt.Errorf("must be between %d and %d", minimum, maximum)
	}
	runtimeconfig.SetPath(doc, path, number)
	return true, "", nil
}

// applyOptionalBool stores a bool at path; a nil value removes the field so
// the runtime falls back to its own default.
func applyOptionalBool(doc map[string]any, path string, value any) (bool, string, error) {
	if value == nil {
		runtimeconfig.DeletePath(doc, path)
		return true, "", nil
	}
	enabled, ok := value.(bool)
	if !ok {
		return false, "", fmt.Errorf("must be a boolean")
	}
	runtimeconfig.SetPath(doc, path, enabled)
	return true, "", nil
}

// applyOptionalInt stores a bounded integer at path; a nil value removes the
// field. Zero is a meaningful Pi setting value and is kept unless it is
// removed by a caller-specific rule.
func applyOptionalInt(doc map[string]any, path string, value any, minimum, maximum int) (bool, string, error) {
	if value == nil {
		runtimeconfig.DeletePath(doc, path)
		return true, "", nil
	}
	number, ok := numericValue(value)
	if !ok {
		return false, "", fmt.Errorf("must be an integer")
	}
	if number < minimum || number > maximum {
		return false, "", fmt.Errorf("must be between %d and %d", minimum, maximum)
	}
	runtimeconfig.SetPath(doc, path, number)
	return true, "", nil
}

// toolListFromValue validates the Pi defaultTools list. Plain names replace
// the built-in defaults; +name/-name add or remove one (Pi 1.7.0 syntax).
func toolListFromValue(value any) ([]any, error) {
	var items []any
	switch v := value.(type) {
	case []any:
		items = v
	case []string:
		for _, item := range v {
			items = append(items, item)
		}
	default:
		return nil, errors.New("must be a list of tool names")
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		name, ok := item.(string)
		if !ok {
			return nil, errors.New("tool names must be strings")
		}
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsAny(name, " \t\r\n") {
			return nil, fmt.Errorf("invalid tool name %q", name)
		}
		if len(name) > 128 {
			return nil, fmt.Errorf("tool name %q is too long", name)
		}
		out = append(out, name)
	}
	return out, nil
}

func validThinkingLevel(level string) bool {
	switch level {
	case "off", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	}
	return false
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
		runtimeconfig.SetPath(doc, "desired.model.model", s)
		return true, "", nil
	case KeyModelBaseURL:
		s, ok := value.(string)
		if !ok {
			return false, "", fmt.Errorf("must be a string (an empty string clears the override)")
		}
		s = strings.TrimSpace(s)
		if s == "" {
			runtimeconfig.DeletePath(doc, "desired.model.gatewayUrl")
			return true, "", nil
		}
		// The worker sends its Controller-issued gateway key to this endpoint,
		// so the escape hatch may change the path, never the origin of the
		// gateway the Controller resolved for the member. Moving to another
		// gateway host is a provider-route change (unified model selector).
		current, _ := runtimeconfig.StringAt(doc, "desired", "model", "gatewayUrl")
		if _, err := runtimeconfig.ValidateGatewayOverride(current, s); err != nil {
			return false, "", err
		}
		runtimeconfig.SetPath(doc, "desired.model.gatewayUrl", s)
		return true, "", nil
	case KeyModelWire:
		s, ok := value.(string)
		if !ok {
			return false, "", fmt.Errorf("must be a string")
		}
		s = strings.TrimSpace(s)
		if s != "openai-completions" && s != "openai-responses" {
			return false, "", fmt.Errorf("must be one of openai-completions, openai-responses")
		}
		runtimeconfig.SetPath(doc, "desired.model.wire", s)
		return true, "", nil
	case KeyModelMaxTokens:
		if value == nil {
			runtimeconfig.DeletePath(doc, "desired.model.maxTokens")
			return true, "", nil
		}
		return applyRuntimeLimit(doc, "desired.model.maxTokens", value, 1, 131072)
	case KeyModelContextWindow:
		if value == nil {
			runtimeconfig.DeletePath(doc, "desired.model.contextWindow")
			return true, "", nil
		}
		number, ok := numericValue(value)
		if !ok {
			return false, "", fmt.Errorf("must be an integer")
		}
		if number < 0 || number > 10000000 {
			return false, "", fmt.Errorf("must be between 0 and 10000000")
		}
		if number == 0 {
			runtimeconfig.DeletePath(doc, "desired.model.contextWindow")
			return true, "", nil
		}
		runtimeconfig.SetPath(doc, "desired.model.contextWindow", number)
		return true, "", nil
	case KeyModelReasoning:
		if value == nil {
			runtimeconfig.DeletePath(doc, "desired.model.reasoning")
			return true, "", nil
		}
		enabled, ok := value.(bool)
		if !ok {
			return false, "", fmt.Errorf("must be a boolean")
		}
		runtimeconfig.SetPath(doc, "desired.model.reasoning", enabled)
		return true, "", nil
	case KeySettingsDefaultTools:
		if value == nil {
			runtimeconfig.DeletePath(doc, "desired.pi.settings.defaultTools")
			return true, "", nil
		}
		tools, err := toolListFromValue(value)
		if err != nil {
			return false, "", err
		}
		runtimeconfig.SetPath(doc, "desired.pi.settings.defaultTools", tools)
		return true, "", nil
	case KeySettingsDefaultThinkingLevel:
		if value == nil {
			runtimeconfig.DeletePath(doc, "desired.pi.settings.defaultThinkingLevel")
			return true, "", nil
		}
		s, ok := value.(string)
		if !ok {
			return false, "", fmt.Errorf("must be a string")
		}
		s = strings.TrimSpace(s)
		if s == "" {
			runtimeconfig.DeletePath(doc, "desired.pi.settings.defaultThinkingLevel")
			return true, "", nil
		}
		if !validThinkingLevel(s) {
			return false, "", fmt.Errorf("must be one of off, minimal, low, medium, high, xhigh, max")
		}
		runtimeconfig.SetPath(doc, "desired.pi.settings.defaultThinkingLevel", s)
		return true, "", nil
	case KeySettingsCompactionEnabled:
		return applyOptionalBool(doc, "desired.pi.settings.compaction.enabled", value)
	case KeySettingsCompactionReserveTokens:
		return applyOptionalInt(doc, "desired.pi.settings.compaction.reserveTokens", value, 0, 10000000)
	case KeySettingsCompactionKeepRecentTokens:
		return applyOptionalInt(doc, "desired.pi.settings.compaction.keepRecentTokens", value, 0, 10000000)
	case KeySettingsRetryEnabled:
		return applyOptionalBool(doc, "desired.pi.settings.retry.enabled", value)
	case KeySettingsRetryMaxRetries:
		return applyOptionalInt(doc, "desired.pi.settings.retry.maxRetries", value, 0, 100)
	case KeySettingsRetryBaseDelayMs:
		return applyOptionalInt(doc, "desired.pi.settings.retry.baseDelayMs", value, 0, 600000)
	case KeySettingsRetryMaxAgentDelayMs:
		return applyOptionalInt(doc, "desired.pi.settings.retry.maxAgentDelayMs", value, 0, 3600000)
	case KeySettingsRetryProviderMaxRetryDelayMs:
		return applyOptionalInt(doc, "desired.pi.settings.retry.provider.maxRetryDelayMs", value, 0, 3600000)
	case KeySettingsBranchSummaryReserveTokens:
		return applyOptionalInt(doc, "desired.pi.settings.branchSummary.reserveTokens", value, 0, 10000000)
	case KeySettingsBranchSummarySkipPrompt:
		return applyOptionalBool(doc, "desired.pi.settings.branchSummary.skipPrompt", value)
	case KeySettingsCodemodeMode:
		if value == nil {
			runtimeconfig.DeletePath(doc, "desired.pi.settings.codemode.mode")
			return true, "", nil
		}
		mode, ok := value.(string)
		if !ok {
			return false, "", fmt.Errorf("must be a string")
		}
		if mode != "on" && mode != "only" {
			return false, "", fmt.Errorf("must be one of on, only")
		}
		runtimeconfig.SetPath(doc, "desired.pi.settings.codemode.mode", mode)
		return true, "", nil
	case KeySettingsCodemodeInlineBudget:
		return applyOptionalInt(doc, "desired.pi.settings.codemode.inlineBudget", value, 0, 100000)
	case KeySettingsEnableSkillCommands:
		return applyOptionalBool(doc, "desired.pi.settings.enableSkillCommands", value)
	case KeySettingsSteeringMode:
		if value == nil {
			runtimeconfig.DeletePath(doc, "desired.pi.settings.steeringMode")
			return true, "", nil
		}
		mode, ok := value.(string)
		if !ok {
			return false, "", fmt.Errorf("must be a string")
		}
		if mode != "all" && mode != "one-at-a-time" {
			return false, "", fmt.Errorf("must be one of all, one-at-a-time")
		}
		runtimeconfig.SetPath(doc, "desired.pi.settings.steeringMode", mode)
		return true, "", nil
	case KeySettingsFollowUpMode:
		if value == nil {
			runtimeconfig.DeletePath(doc, "desired.pi.settings.followUpMode")
			return true, "", nil
		}
		mode, ok := value.(string)
		if !ok {
			return false, "", fmt.Errorf("must be a string")
		}
		if mode != "all" && mode != "one-at-a-time" {
			return false, "", fmt.Errorf("must be one of all, one-at-a-time")
		}
		runtimeconfig.SetPath(doc, "desired.pi.settings.followUpMode", mode)
		return true, "", nil
	case KeyMCPServers:
		servers, err := mcpServersFromValue(value)
		if err != nil {
			return false, "", err
		}
		runtimeconfig.SetPath(doc, "desired.mcpServers", servers)
		return true, "", nil
	case KeyRuntimeMaxRoomProcesses:
		return applyRuntimeLimit(doc, "desired.pi.maxRoomProcesses", value, 1, 64)
	case KeyRuntimeIdleReapMinutes:
		return applyRuntimeLimit(doc, "desired.pi.idleReapMinutes", value, 1, 1440)
	case KeyRuntimeTurnTimeoutSeconds:
		return applyRuntimeLimit(doc, "desired.pi.turnTimeoutSeconds", value, 60, 86400)
	case KeyRuntimeMirrorIntervalSeconds:
		return applyRuntimeLimit(doc, "desired.pi.mirrorIntervalSeconds", value, 5, 3600)
	case KeyRuntimePackageOpTimeoutSeconds:
		if value == nil {
			runtimeconfig.DeletePath(doc, "desired.pi.packageOpTimeoutSeconds")
			return true, "", nil
		}
		return applyRuntimeLimit(doc, "desired.pi.packageOpTimeoutSeconds", value, 60, 86400)
	case KeyModelProvider:
		return false, "managed members are always projected with the gateway provider id agentteams-gateway; the AI route resolves the provider from the Worker spec", nil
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
		if v, ok := m["wire"].(string); ok && v != "" {
			model["wire"] = v
		}
		if v, ok := m["maxTokens"]; ok {
			if number, ok := numericValue(v); ok {
				model["maxTokens"] = number
			}
		}
		if v, ok := m["contextWindow"]; ok {
			if number, ok := numericValue(v); ok && number > 0 {
				model["contextWindow"] = number
			}
		}
		// The surface shows the effective context window: an explicit override
		// wins, otherwise the controller model-catalog default projected into
		// catalogContextWindow.
		if _, ok := model["contextWindow"]; !ok {
			if v, ok := m["catalogContextWindow"]; ok {
				if number, ok := numericValue(v); ok && number > 0 {
					model["contextWindow"] = number
				}
			}
		}
		if v, ok := m["reasoning"].(bool); ok {
			model["reasoning"] = v
		}
	}
	if len(model) > 0 {
		values["model"] = model
	}
	// v8 assigned MCP servers, keyed by name for the object editor. Entries
	// that cannot be materialised are skipped, matching the surface shape.
	if servers, ok := desired["mcpServers"].([]any); ok {
		mcpServers := map[string]any{}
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
			server := map[string]any{"url": rawURL}
			if transport, ok := entry["transport"].(string); ok && strings.TrimSpace(transport) != "" {
				server["transport"] = transport
			}
			mcpServers[name] = server
		}
		values["mcp"] = map[string]any{"servers": mcpServers}
	}
	if pi, ok := desired["pi"].(map[string]any); ok {
		runtime := map[string]any{}
		for _, key := range []string{"maxRoomProcesses", "idleReapMinutes", "turnTimeoutSeconds", "mirrorIntervalSeconds", "packageOpTimeoutSeconds"} {
			if number, ok := numericValue(pi[key]); ok {
				runtime[key] = number
			}
		}
		if len(runtime) > 0 {
			values["runtime"] = runtime
		}
		if settings, ok := pi["settings"].(map[string]any); ok {
			projected := map[string]any{}
			if tools, ok := settings["defaultTools"]; ok {
				projected["defaultTools"] = tools
			}
			if level, ok := settings["defaultThinkingLevel"].(string); ok && level != "" {
				projected["defaultThinkingLevel"] = level
			}
			for _, section := range []string{"compaction", "retry"} {
				if raw, ok := settings[section].(map[string]any); ok {
					field := map[string]any{}
					for k, v := range raw {
						switch k {
						case "enabled":
							if _, ok := v.(bool); ok {
								field[k] = v
							}
						case "reserveTokens", "keepRecentTokens", "maxRetries", "baseDelayMs":
							if number, ok := numericValue(v); ok {
								field[k] = number
							}
						}
					}
					if len(field) > 0 {
						projected[section] = field
					}
				}
			}
			if len(projected) > 0 {
				values["settings"] = projected
			}
		}
	}
	return values
}

// mcpServersToObject converts the document's desired.mcpServers list (the
// v1beta1.MCPServer shape) to the surface's object form keyed by server
// name.

// mcpServersFromValue converts the surface's object form (leniently also a
// list of name/url entries) to the document's []any form, strictly
// validating each entry.
func mcpServersFromValue(value any) ([]any, error) {
	var pairs [][2]any // [name, entry]
	switch v := value.(type) {
	case map[string]any:
		names := make([]string, 0, len(v))
		for name := range v {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if strings.TrimSpace(name) == "" {
				return nil, errors.New("MCP server names must be non-empty")
			}
			if !mcpServerNamePattern.MatchString(name) {
				return nil, fmt.Errorf("MCP server name %q may contain only letters, digits, _ and -", name)
			}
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
			if !mcpServerNamePattern.MatchString(name) {
				return nil, fmt.Errorf("MCP server name %q may contain only letters, digits, _ and -", name)
			}
			pairs = append(pairs, [2]any{name, entry})
		}
	default:
		return nil, errors.New("mcp.servers must be an object (or list) of server entries")
	}

	out := make([]any, 0, len(pairs))
	for _, pair := range pairs {
		name := pair[0].(string)
		entry := pair[1].(map[string]any)
		url, _ := entry["url"].(string)
		if strings.TrimSpace(url) == "" {
			return nil, fmt.Errorf("MCP server %q requires a non-empty url", name)
		}
		srv := map[string]any{"name": name, "url": url}
		if t, ok := entry["transport"].(string); ok && strings.TrimSpace(t) != "" {
			srv["transport"] = t
		}
		if app, ok := entry["approvals"]; ok {
			appObj, ok := app.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("MCP server %q approvals must be an object", name)
			}
			approved := map[string]any{}
			for _, k := range []string{"tools", "mode"} {
				if s, ok := appObj[k].(string); ok && strings.TrimSpace(s) != "" {
					approved[k] = s
				} else if _, present := appObj[k]; present {
					return nil, fmt.Errorf("MCP server %q approvals.%s must be a non-empty string", name, k)
				}
			}
			for k := range appObj {
				if k != "tools" && k != "mode" {
					return nil, fmt.Errorf("MCP server %q approvals has unknown field %q", name, k)
				}
			}
			if len(approved) > 0 {
				srv["approvals"] = approved
			}
		}
		for k := range entry {
			if k != "url" && k != "transport" && k != "approvals" && k != "name" {
				return nil, fmt.Errorf("MCP server %q has unknown field %q", name, k)
			}
		}
		out = append(out, srv)
	}
	return out, nil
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

// pendingRestartKeys keeps only written/changed keys whose declared apply
// kind is restart. Pi next-turn fields are consumed by the bridge's renderer
// and idle room recycle, so reporting them as pendingRestart would be wrong.
func pendingRestartKeys(surface runtimeconfig.Surface, keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		if field, ok := surface.Field(key); ok && field.Applies == runtimeconfig.AppliesRestart {
			out = append(out, key)
		}
	}
	return restartKeys(out)
}

// restartKeys normalizes a written-key list into the pendingRestart contract.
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

// changedKeys lists the declared keys whose projected value differs.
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
