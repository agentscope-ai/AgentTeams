package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

// ManagerConfigStore serializes embedded-mode updates to the Manager Agent's
// openclaw.json.
//
// All state is persisted to OSS (MinIO) so that the Manager Agent container
// can access it via mc mirror — this avoids cross-container filesystem issues.
//
// In incluster mode, construct with nil OSS — Enabled() will return false
// and all methods become no-ops.
type ManagerConfigStore struct {
	OSS          oss.StorageClient
	MatrixDomain string
	ManagerName  string // Manager agent name, default "manager"
	AgentFSDir   string // local filesystem root for agent workspaces (embedded: shared mount with manager)

	mu sync.Mutex // serializes openclaw.json read-modify-write cycles
}

// ManagerConfigStoreConfig holds configuration for constructing a ManagerConfigStore.
type ManagerConfigStoreConfig struct {
	OSS          oss.StorageClient
	MatrixDomain string
	ManagerName  string
	AgentFSDir   string
}

func NewManagerConfigStore(cfg ManagerConfigStoreConfig) *ManagerConfigStore {
	managerName := cfg.ManagerName
	if managerName == "" {
		managerName = "manager"
	}
	return &ManagerConfigStore{
		OSS:          cfg.OSS,
		MatrixDomain: cfg.MatrixDomain,
		ManagerName:  managerName,
		AgentFSDir:   cfg.AgentFSDir,
	}
}

// Enabled reports whether Manager config storage is configured.
func (l *ManagerConfigStore) Enabled() bool {
	return l != nil && l.OSS != nil
}

// MatrixUserID builds a full Matrix user ID from a localpart username.
func (l *ManagerConfigStore) MatrixUserID(name string) string {
	return fmt.Sprintf("@%s:%s", name, l.MatrixDomain)
}

func (l *ManagerConfigStore) managerAgentPrefix() string {
	return fmt.Sprintf("agents/%s", l.ManagerName)
}

// managerLocalConfigPath returns the local filesystem path for the manager's openclaw.json.
// In embedded mode, this is a shared mount with the manager container.
func (l *ManagerConfigStore) managerLocalConfigPath() string {
	if l.AgentFSDir == "" {
		return ""
	}
	return fmt.Sprintf("%s/%s/openclaw.json", l.AgentFSDir, l.ManagerName)
}

// writeManagerLocalConfig writes openclaw.json to the local filesystem (shared
// mount) only when no local config exists yet. The Manager's start script owns
// the live file after first boot: replacing it from the Controller on every
// reconcile changes the authored revision under OpenClaw's startup config
// guard and can trap the Manager in a restart loop.
func (l *ManagerConfigStore) writeManagerLocalConfig(data []byte) {
	path := l.managerLocalConfigPath()
	if path == "" {
		return
	}
	if _, err := os.Stat(path); err == nil {
		return
	} else if !os.IsNotExist(err) {
		fmt.Printf("warning: cannot inspect manager local config %s: %v\n", path, err)
		return
	}
	if err := writeManagerLocalConfigAtomic(path, data); err != nil {
		// Non-fatal: MinIO is the source of truth
		fmt.Printf("warning: failed to write manager local config %s: %v\n", path, err)
	}
}

// writeManagerLocalConfigAtomic replaces the shared Manager config without
// exposing a truncated/invalid file to OpenClaw's config reader.
func writeManagerLocalConfigAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".openclaw.json.tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// --- Manager Config ---

// PutManagerRuntimeConfig preserves Controller-managed communication policy
// across model/package reconciles, using the same lock as membership updates.
func (l *ManagerConfigStore) PutManagerRuntimeConfig(ctx context.Context, doc memberRuntimeConfigDocument) error {
	return l.putManagerRuntimeConfig(ctx, doc, nil)
}

func (l *ManagerConfigStore) putManagerRuntimeConfig(ctx context.Context, doc memberRuntimeConfigDocument, project func(*memberRuntimeConfigDocument) error) error {
	if !l.Enabled() {
		return fmt.Errorf("manager runtime storage is not configured")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := memberRuntimeConfigObjectKey(l.ManagerName)
	if err := l.preserveChannelPolicy(ctx, &doc); err != nil {
		return err
	}
	if project != nil {
		if err := project(&doc); err != nil {
			return err
		}
	}
	changed, err := preserveRuntimeConfigGeneration(ctx, l.OSS, key, &doc)
	if err != nil {
		return err
	}
	if !changed {
		return nil // Effective content unchanged: no rewrite, no version bump, no storage churn.
	}
	payload, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	return l.OSS.PutObject(ctx, key, payload)
}

// preserveChannelPolicy copies the Controller-managed communication policy of
// the stored Manager runtime document onto doc, falling back to the legacy
// openclaw.json group allowlist for an install that has not migrated yet.
// Membership updates (UpdateManagerGroupAllowFrom) write the stored policy, so
// every reconcile-originated document must carry it before its Matrix
// transport block is projected from that policy.
func (l *ManagerConfigStore) preserveChannelPolicy(ctx context.Context, doc *memberRuntimeConfigDocument) error {
	key := memberRuntimeConfigObjectKey(l.ManagerName)
	data, err := l.OSS.GetObject(ctx, key)
	if err == nil {
		var previous memberRuntimeConfigDocument
		if err := yaml.Unmarshal(data, &previous); err != nil {
			return err
		}
		doc.Desired.ChannelPolicy = previous.Desired.ChannelPolicy
	} else if !os.IsNotExist(err) {
		return err
	} else if legacy, err := l.OSS.GetObject(ctx, l.managerAgentPrefix()+"/openclaw.json"); err == nil {
		var config map[string]interface{}
		if err := json.Unmarshal(legacy, &config); err != nil {
			return err
		}
		channels, _ := config["channels"].(map[string]interface{})
		matrix, _ := channels["matrix"].(map[string]interface{})
		doc.Desired.ChannelPolicy = &v1beta1.ChannelPolicySpec{GroupAllowExtra: extractStringSlice(matrix["groupAllowFrom"])}
	}
	if doc.Desired.ChannelPolicy == nil {
		doc.Desired.ChannelPolicy = &v1beta1.ChannelPolicySpec{}
	}
	return nil
}

// Channel policy accepts local names as well as full Matrix IDs.
func (l *ManagerConfigStore) memberDenied(id string, deny []string) bool {
	for _, entry := range deny {
		if entry == id || (!strings.HasPrefix(entry, "@") && l.MatrixUserID(entry) == id) {
			return true
		}
	}
	return false
}

func updateManagerMember(ids *[]string, id string, add bool) bool {
	if add {
		if containsString(*ids, id) {
			return false
		}
		*ids = append(*ids, id)
		return true
	}
	before := len(*ids)
	*ids = slices.DeleteFunc(*ids, func(current string) bool { return current == id })
	return len(*ids) != before
}

func (l *ManagerConfigStore) updateManagerRuntimeAllowFrom(ctx context.Context, matrixID string, add, human bool) (bool, error) {
	key := memberRuntimeConfigObjectKey(l.ManagerName)
	data, err := l.OSS.GetObject(ctx, key)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	var doc memberRuntimeConfigDocument
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return true, err
	}
	if doc.Desired.ChannelPolicy == nil {
		doc.Desired.ChannelPolicy = &v1beta1.ChannelPolicySpec{}
	}
	policy := doc.Desired.ChannelPolicy
	// Keep the live transport and desired membership in the same write.
	// Older documents without transport are populated at the next deploy.
	var transport map[string]any
	if doc.Matrix != nil {
		transport = doc.Matrix.Transport
	}
	changed := updateManagerMember(&policy.GroupAllowExtra, matrixID, add)
	if transport != nil {
		changed = updateGroupAllowFrom(transport, matrixID, add && !l.memberDenied(matrixID, policy.GroupDenyExtra)) || changed
	}
	if human {
		changed = updateManagerMember(&policy.DmAllowExtra, matrixID, add) || changed
		if transport != nil {
			changed = updateHumanDMAllowFrom(transport, matrixID, add && !l.memberDenied(matrixID, policy.DmDenyExtra)) || changed
		}
	}
	if !changed {
		return backend.UsesMemberRuntimeConfig(doc.Member.Runtime), nil
	}
	changed, err = preserveRuntimeConfigGeneration(ctx, l.OSS, key, &doc)
	if err != nil {
		return true, err
	}
	if !changed {
		return backend.UsesMemberRuntimeConfig(doc.Member.Runtime), nil
	}
	payload, err := yaml.Marshal(doc)
	if err != nil {
		return true, err
	}
	if err := l.OSS.PutObject(ctx, key, payload); err != nil {
		return true, err
	}
	// Legacy Harnesses consume openclaw.json as well as the role contract.
	return backend.UsesMemberRuntimeConfig(doc.Member.Runtime), nil
}

// PutManagerConfig writes the Manager's openclaw.json to OSS, merging the
// new config with any existing groupAllowFrom entries to avoid overwriting
// additions made by UpdateManagerGroupAllowFrom (e.g. team leader IDs).
func (l *ManagerConfigStore) PutManagerConfig(configJSON []byte) error {
	if !l.Enabled() {
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	ctx := context.Background()
	key := l.managerAgentPrefix() + "/openclaw.json"

	// Read existing config to preserve user customizations on top of the
	// generated defaults: groupAllowFrom additions plus user-modified plugin
	// entries (e.g. memory-core dreaming schedule, extra load paths).
	existingData, err := l.OSS.GetObject(ctx, key)
	if runtimeData, runtimeErr := l.OSS.GetObject(ctx, memberRuntimeConfigObjectKey(l.ManagerName)); runtimeErr == nil {
		var doc memberRuntimeConfigDocument
		if err := yaml.Unmarshal(runtimeData, &doc); err != nil {
			return err
		}
		if doc.Desired.ChannelPolicy != nil {
			existingCfg := map[string]interface{}{}
			if len(existingData) > 0 {
				if err := json.Unmarshal(existingData, &existingCfg); err != nil {
					return err
				}
			}
			var newCfg map[string]interface{}
			if err := json.Unmarshal(configJSON, &newCfg); err != nil {
				return err
			}
			// Current Harness membership replaces the stale legacy allow-list.
			policy := map[string]interface{}{"channels": map[string]interface{}{"matrix": map[string]interface{}{
				"groupAllowFrom": doc.Desired.ChannelPolicy.GroupAllowExtra,
			}}}
			mergeGroupAllowFrom(policy, newCfg)
			existingCfg["channels"] = newCfg["channels"]
			existingData, err = json.Marshal(existingCfg)
			if err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(runtimeErr) {
		return runtimeErr
	}
	if err == nil && len(existingData) > 0 {
		var existingCfg map[string]interface{}
		var newCfg map[string]interface{}
		if json.Unmarshal(existingData, &existingCfg) == nil && json.Unmarshal(configJSON, &newCfg) == nil {
			mergeGroupAllowFrom(existingCfg, newCfg)
			if merged, mErr := json.MarshalIndent(newCfg, "", "  "); mErr == nil {
				configJSON = merged
			}
		}
		if pluginMerged, pErr := mergeUserPluginConfig(configJSON, existingData); pErr != nil {
			log.Log.WithName("manager-config").Error(pErr, "plugin config merge failed, using generated config", "key", key)
		} else {
			configJSON = pluginMerged
		}
	}

	if err := l.OSS.PutObject(ctx, key, configJSON); err != nil {
		return err
	}
	// First boot may need the generated file on the shared workspace, but an
	// existing local file is authoritative and must not be replaced here.
	l.writeManagerLocalConfig(configJSON)
	return nil
}

// mergeGroupAllowFrom copies any extra groupAllowFrom entries from old config
// into new config, preserving IDs added by UpdateManagerGroupAllowFrom.
func mergeGroupAllowFrom(oldCfg, newCfg map[string]interface{}) {
	oldChannels, _ := oldCfg["channels"].(map[string]interface{})
	newChannels, _ := newCfg["channels"].(map[string]interface{})
	if oldChannels == nil || newChannels == nil {
		return
	}
	oldMatrix, _ := oldChannels["matrix"].(map[string]interface{})
	newMatrix, _ := newChannels["matrix"].(map[string]interface{})
	if oldMatrix == nil || newMatrix == nil {
		return
	}

	oldAllow := extractStringSlice(oldMatrix["groupAllowFrom"])
	newAllow := extractStringSlice(newMatrix["groupAllowFrom"])

	// Add any entries from old that are missing in new
	for _, id := range oldAllow {
		found := false
		for _, nid := range newAllow {
			if nid == id {
				found = true
				break
			}
		}
		if !found {
			newAllow = append(newAllow, id)
		}
	}
	newMatrix["groupAllowFrom"] = newAllow
}

// UpdateManagerGroupAllowFrom adds or removes a worker Matrix ID from the
// Manager's openclaw.json groupAllowFrom list via OSS.
func (l *ManagerConfigStore) UpdateManagerGroupAllowFrom(workerMatrixID string, add bool) error {
	return l.updateManagerAllowFrom(workerMatrixID, add, false)
}

// L1 Humans need both DM and group sender permission: legacy Matrix adapters
// can classify a direct room as a group until their next membership sync.
func (l *ManagerConfigStore) UpdateManagerHumanAllowFrom(matrixID string, add bool) error {
	return l.updateManagerAllowFrom(matrixID, add, true)
}

func (l *ManagerConfigStore) updateManagerAllowFrom(workerMatrixID string, add, human bool) error {
	if !l.Enabled() {
		return nil
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	ctx := context.Background()
	if handled, err := l.updateManagerRuntimeAllowFrom(ctx, workerMatrixID, add, human); handled {
		return err
	}
	key := l.managerAgentPrefix() + "/openclaw.json"

	data, err := l.OSS.GetObject(ctx, key)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read manager config from OSS: %w", err)
	}

	var config map[string]interface{}
	if err := json.Unmarshal(data, &config); err != nil {
		return fmt.Errorf("parse manager config: %w", err)
	}

	channels, _ := config["channels"].(map[string]interface{})
	if channels == nil {
		return nil
	}
	matrixCfg, _ := channels["matrix"].(map[string]interface{})
	if matrixCfg == nil {
		return nil
	}

	changed := updateGroupAllowFrom(matrixCfg, workerMatrixID, add)
	if human {
		changed = updateHumanDMAllowFrom(matrixCfg, workerMatrixID, add) || changed
	}
	if changed {
		out, err := json.MarshalIndent(config, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal manager config: %w", err)
		}
		if err := l.OSS.PutObject(ctx, key, out); err != nil {
			return err
		}
	}
	// Keep an already-running Manager's local allowlist in sync without
	// replacing its entire local config (which may contain Manager-owned
	// fields and customizations).
	l.updateManagerLocalAllowFrom(workerMatrixID, add, human)
	return nil
}

// updateGroupAllowFrom applies an allowlist mutation and reports whether it
// changed the slice. Keeping the local and OSS paths on one mutator prevents
// the two copies from drifting.
func updateGroupAllowFrom(matrixCfg map[string]interface{}, workerMatrixID string, add bool) bool {
	return updateAllowFrom(matrixCfg, "groupAllowFrom", workerMatrixID, add)
}

func updateAllowFrom(matrixCfg map[string]interface{}, key, workerMatrixID string, add bool) bool {
	allowList := extractStringSlice(matrixCfg[key])
	if add {
		for _, id := range allowList {
			if id == workerMatrixID {
				return false
			}
		}
		allowList = append(allowList, workerMatrixID)
	} else {
		filtered := make([]string, 0, len(allowList))
		for _, id := range allowList {
			if id != workerMatrixID {
				filtered = append(filtered, id)
			}
		}
		if len(filtered) == len(allowList) {
			return false
		}
		allowList = filtered
	}
	matrixCfg[key] = allowList
	return true
}

// updateManagerLocalGroupAllowFrom mutates only the allowlist in the live
// local Manager config, preserving Manager-owned fields and customizations.
func (l *ManagerConfigStore) updateManagerLocalGroupAllowFrom(workerMatrixID string, add bool) {
	l.updateManagerLocalAllowFrom(workerMatrixID, add, false)
}

func (l *ManagerConfigStore) updateManagerLocalAllowFrom(workerMatrixID string, add, human bool) {
	path := l.managerLocalConfigPath()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var config map[string]interface{}
	if err := json.Unmarshal(data, &config); err != nil {
		return
	}
	channels, _ := config["channels"].(map[string]interface{})
	if channels == nil {
		return
	}
	matrixCfg, _ := channels["matrix"].(map[string]interface{})
	if matrixCfg == nil {
		return
	}
	changed := updateGroupAllowFrom(matrixCfg, workerMatrixID, add)
	if human {
		changed = updateHumanDMAllowFrom(matrixCfg, workerMatrixID, add) || changed
	}
	if !changed {
		return
	}
	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return
	}
	if err := writeManagerLocalConfigAtomic(path, out); err != nil {
		fmt.Printf("warning: failed to update manager local allowlist %s: %v\n", path, err)
	}
}

func updateHumanDMAllowFrom(matrixCfg map[string]interface{}, matrixID string, add bool) bool {
	dm, _ := matrixCfg["dm"].(map[string]interface{})
	if dm == nil {
		dm = map[string]interface{}{}
		matrixCfg["dm"] = dm
	}
	return updateAllowFrom(dm, "allowFrom", matrixID, add)
}

func extractStringSlice(v interface{}) []string {
	if v == nil {
		return nil
	}
	switch arr := v.(type) {
	case []interface{}:
		result := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				result = append(result, s)
			}
		}
		return result
	case []string:
		return arr
	}
	return nil
}
