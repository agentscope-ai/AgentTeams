package oss

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/keymutex"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// MinIOAdminClient implements StorageAdminClient for embedded-mode MinIO.
// It uses the `mc admin` CLI to manage users and policies.
type MinIOAdminClient struct {
	config     Config
	aliasReady bool
	aliasMu    sync.Mutex
	locks      keymutex.KeyMutex
	recent     *cache.LRUExpireCache
}

// NewMinIOAdminClient creates a StorageAdminClient for managing MinIO users.
func NewMinIOAdminClient(cfg Config) *MinIOAdminClient {
	if cfg.MCBinary == "" {
		cfg.MCBinary = "mc"
	}
	if cfg.Alias == "" {
		cfg.Alias = "agentteams"
	}
	return &MinIOAdminClient{
		config: cfg,
		locks:  keymutex.NewHashed(32),
		recent: cache.NewLRUExpireCache(4096),
	}
}

type storageRefreshKey struct{}

// WithStorageRefresh lets routine reconciliation reuse a recent successful
// write. Explicit provisioning and repairs always contact storage.
func WithStorageRefresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, storageRefreshKey{}, true)
}

// A hit never extends the window. Reapply on the next refresh after expiry
// to repair missing users, detached policies and other out-of-band changes.
const refreshWindow = 30 * time.Second

func (c *MinIOAdminClient) unchanged(ctx context.Context, key string, digest [sha256.Size]byte) bool {
	if ctx.Value(storageRefreshKey{}) == true {
		if previous, ok := c.recent.Get(key); ok && previous == digest {
			return true
		}
	}
	// A failed or partially applied update makes the prior result uncertain.
	c.recent.Remove(key)
	return false
}

func (c *MinIOAdminClient) ensureAlias(ctx context.Context) error {
	c.aliasMu.Lock()
	defer c.aliasMu.Unlock()
	if c.aliasReady || c.config.Endpoint == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, c.config.MCBinary, "alias", "set", c.config.Alias, c.config.Endpoint, c.config.AccessKey, c.config.SecretKey)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mc alias set: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}
	c.aliasReady = true
	return nil
}

func (c *MinIOAdminClient) EnsureUser(ctx context.Context, username, password string) error {
	c.locks.LockKey(username)
	defer c.locks.UnlockKey(username)
	digest := sha256.Sum256([]byte(password))
	if c.unchanged(ctx, "user/"+username, digest) {
		return nil
	}
	c.recent.Remove("policy/" + username)
	if err := c.ensureAlias(ctx); err != nil {
		return err
	}
	logger := log.FromContext(ctx)
	logger.Info("ensuring MinIO user", "user", username, "alias", c.config.Alias)
	// mc admin user add is idempotent — updates password if user exists
	_, err := c.runMCAdmin(ctx, "user", "add", c.config.Alias, username, password)
	if err != nil && !strings.Contains(err.Error(), "already") {
		return fmt.Errorf("ensure minio user %s: %w", username, err)
	}
	if err == nil {
		c.recent.Add("user/"+username, digest, refreshWindow)
	}
	logger.Info("MinIO user ensured", "user", username, "alias", c.config.Alias)
	return nil
}

func (c *MinIOAdminClient) EnsurePolicy(ctx context.Context, req PolicyRequest) error {
	c.locks.LockKey(req.WorkerName)
	defer c.locks.UnlockKey(req.WorkerName)

	if err := c.ensureAlias(ctx); err != nil {
		return err
	}
	policyName := "worker-" + req.WorkerName
	bucket := req.Bucket
	if bucket == "" {
		bucket = c.config.Bucket
	}

	policy := c.buildWorkerPolicy(req.WorkerName, bucket, req.TeamName, req.IsManager, req.IsLeader)
	promptNames := req.ProtectedPromptNames
	if req.ProtectWorkspacePrompt {
		promptNames = append(append([]string(nil), promptNames...), req.WorkerName)
	}
	if len(promptNames) != 0 {
		resources := make([]string, 0, 3*len(promptNames))
		for _, name := range promptNames {
			if len(validation.IsDNS1123Label(name)) != 0 {
				return fmt.Errorf("invalid protected prompt storage identity %q", name)
			}
			for _, file := range []string{"AGENTS.md", "IDENTITY.md", "SOUL.md"} {
				resources = append(resources, fmt.Sprintf("arn:aws:s3:::%s/agents/%s/%s", bucket, name, file))
			}
		}
		policy.Statement = append(policy.Statement, s3PolicyStatement{
			Effect:   "Deny",
			Action:   []string{"s3:PutObject", "s3:DeleteObject"},
			Resource: resources,
		})
	}
	policyJSON, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal policy: %w", err)
	}

	key := "policy/" + req.WorkerName
	digest := sha256.Sum256(policyJSON)
	if c.unchanged(ctx, key, digest) {
		return nil
	}
	logger := log.FromContext(ctx)
	logger.Info("ensuring MinIO worker policy",
		"worker", req.WorkerName,
		"policy", policyName,
		"bucket", bucket,
		"team", req.TeamName,
		"isManager", req.IsManager,
		"listPrefixes", policyListPrefixes(policy),
		"objectResources", policyObjectResources(policy),
	)
	policyFile, err := os.CreateTemp("", "agentteams-policy-*.json")
	if err != nil {
		return fmt.Errorf("create policy temp file: %w", err)
	}
	defer os.Remove(policyFile.Name())

	if _, err := policyFile.Write(policyJSON); err != nil {
		policyFile.Close()
		return fmt.Errorf("write policy file: %w", err)
	}
	policyFile.Close()

	// MinIO overwrites an existing policy with the same name. Keep it attached
	// while replacing its document so active Workers never lose storage access.
	if _, err := c.runMCAdmin(ctx, "policy", "create", c.config.Alias, policyName, policyFile.Name()); err != nil {
		return fmt.Errorf("create policy %s: %w", policyName, err)
	}
	logger.Info("MinIO worker policy created", "worker", req.WorkerName, "policy", policyName, "bucket", bucket)
	if _, err := c.runMCAdmin(ctx, "policy", "attach", c.config.Alias, policyName, "--user", req.WorkerName); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "already attached") {
			// A missing user can also cause an attachment failure.
			c.recent.Remove("user/" + req.WorkerName)
			return fmt.Errorf("attach policy %s to user %s: %w", policyName, req.WorkerName, err)
		}
	}
	c.recent.Add(key, digest, refreshWindow)
	logger.Info("MinIO worker policy attached", "worker", req.WorkerName, "policy", policyName, "bucket", bucket)
	return nil
}

func policyListPrefixes(policy s3Policy) []string {
	if len(policy.Statement) < 2 || policy.Statement[1].Condition == nil {
		return nil
	}
	stringLike, ok := policy.Statement[1].Condition["StringLike"].(map[string]interface{})
	if !ok {
		return nil
	}
	prefixes, ok := stringLike["s3:prefix"].([]string)
	if !ok {
		return nil
	}
	return append([]string(nil), prefixes...)
}

func policyObjectResources(policy s3Policy) []string {
	if len(policy.Statement) < 3 {
		return nil
	}
	return append([]string(nil), policy.Statement[2].Resource...)
}

func (c *MinIOAdminClient) DeleteUser(ctx context.Context, username string) error {
	c.locks.LockKey(username)
	defer c.locks.UnlockKey(username)
	c.recent.Remove("user/" + username)
	c.recent.Remove("policy/" + username)
	if err := c.ensureAlias(ctx); err != nil {
		return err
	}
	policyName := "worker-" + username
	// Detach and remove policy first (ignore errors)
	c.runMCAdmin(ctx, "policy", "detach", c.config.Alias, policyName, "--user", username)
	c.runMCAdmin(ctx, "policy", "remove", c.config.Alias, policyName)
	// Remove user
	_, err := c.runMCAdmin(ctx, "user", "remove", c.config.Alias, username)
	if err != nil && !strings.Contains(err.Error(), "does not exist") {
		return fmt.Errorf("delete minio user %s: %w", username, err)
	}
	return nil
}

type s3Policy struct {
	Version   string              `json:"Version"`
	Statement []s3PolicyStatement `json:"Statement"`
}

type s3PolicyStatement struct {
	Effect    string                 `json:"Effect"`
	Action    []string               `json:"Action"`
	Resource  []string               `json:"Resource"`
	Condition map[string]interface{} `json:"Condition,omitempty"`
}

func (c *MinIOAdminClient) buildWorkerPolicy(workerName, bucket, teamName string, isManager, isLeader bool) s3Policy {
	listPrefixes := []string{
		"agents",
		"agents/",
		fmt.Sprintf("agents/%s", workerName),
		fmt.Sprintf("agents/%s/", workerName),
		fmt.Sprintf("agents/%s/*", workerName),
		fmt.Sprintf("agents/%s/openclaw.json", workerName),
		fmt.Sprintf("agents/%s/SOUL.md", workerName),
		fmt.Sprintf("agents/%s/AGENTS.md", workerName),
		fmt.Sprintf("agents/%s/HEARTBEAT.md", workerName),
		fmt.Sprintf("agents/%s/config", workerName),
		fmt.Sprintf("agents/%s/config/", workerName),
		fmt.Sprintf("agents/%s/config/*", workerName),
		"shared",
		"shared/",
		"shared/tasks",
		"shared/tasks/",
		"shared/tasks/*",
		"shared/events",
		"shared/events/",
		"shared/events/*",
	}
	rwResources := []string{
		fmt.Sprintf("arn:aws:s3:::%s/agents/%s", bucket, workerName),
		fmt.Sprintf("arn:aws:s3:::%s/agents/%s/", bucket, workerName),
		fmt.Sprintf("arn:aws:s3:::%s/agents/%s/*", bucket, workerName),
		fmt.Sprintf("arn:aws:s3:::%s/shared/tasks", bucket),
		fmt.Sprintf("arn:aws:s3:::%s/shared/tasks/", bucket),
		fmt.Sprintf("arn:aws:s3:::%s/shared/tasks/*", bucket),
		fmt.Sprintf("arn:aws:s3:::%s/shared/events", bucket),
		fmt.Sprintf("arn:aws:s3:::%s/shared/events/", bucket),
		fmt.Sprintf("arn:aws:s3:::%s/shared/events/*", bucket),
	}

	if isManager {
		listPrefixes = append(listPrefixes,
			"agents/*",
			"manager",
			"manager/",
			"manager/*",
		)
		rwResources = append(rwResources,
			fmt.Sprintf("arn:aws:s3:::%s/agents/*", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/manager", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/manager/", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/manager/*", bucket),
		)
	} else {
		listPrefixes = append(listPrefixes,
			"agentteams-config",
			"agentteams-config/",
			"agentteams-config/packages",
			"agentteams-config/packages/",
			"agentteams-config/packages/*",
		)
	}

	if isLeader {
		// Team Leaders write project reports (shared/projects/<key>/result.md);
		// ordinary workers do not get shared/projects/ or shared/reports/.
		listPrefixes = append(listPrefixes,
			"shared/projects",
			"shared/projects/",
			"shared/projects/*",
		)
		rwResources = append(rwResources,
			fmt.Sprintf("arn:aws:s3:::%s/shared/projects", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/shared/projects/", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/shared/projects/*", bucket),
		)
	}
	if teamName != "" {
		listPrefixes = append(listPrefixes,
			"teams",
			"teams/",
			fmt.Sprintf("teams/%s", teamName),
			fmt.Sprintf("teams/%s/", teamName),
			fmt.Sprintf("teams/%s/*", teamName),
		)
		rwResources = append(rwResources,
			fmt.Sprintf("arn:aws:s3:::%s/teams/%s", bucket, teamName),
			fmt.Sprintf("arn:aws:s3:::%s/teams/%s/", bucket, teamName),
			fmt.Sprintf("arn:aws:s3:::%s/teams/%s/*", bucket, teamName),
		)
	}

	statements := []s3PolicyStatement{
		{
			Effect:   "Allow",
			Action:   []string{"s3:GetBucketLocation"},
			Resource: []string{fmt.Sprintf("arn:aws:s3:::%s", bucket)},
		},
		{
			Effect:   "Allow",
			Action:   []string{"s3:ListBucket"},
			Resource: []string{fmt.Sprintf("arn:aws:s3:::%s", bucket)},
			Condition: map[string]interface{}{
				"StringLike": map[string]interface{}{
					"s3:prefix": listPrefixes,
				},
			},
		},
		{
			Effect:   "Allow",
			Action:   []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"},
			Resource: rwResources,
		},
	}
	if !isManager {
		statements = append(statements,
			s3PolicyStatement{
				Effect: "Allow",
				Action: []string{"s3:GetObject"},
				Resource: []string{
					fmt.Sprintf("arn:aws:s3:::%s/agentteams-config/packages", bucket),
					fmt.Sprintf("arn:aws:s3:::%s/agentteams-config/packages/", bucket),
					fmt.Sprintf("arn:aws:s3:::%s/agentteams-config/packages/*", bucket),
				},
			},
		)
	}
	// Native sync must not bypass Task CAS or overwrite Worker configuration.
	// The Controller writes these control objects with its own storage identity.
	statements = append(statements, s3PolicyStatement{
		Effect: "Deny",
		Action: []string{"s3:PutObject", "s3:DeleteObject"},
		Resource: []string{
			fmt.Sprintf("arn:aws:s3:::%s/teams/*/roles/*", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/manager/roles/*", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/agents/*/runtime/runtime.yaml", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/agents/*/runtime/compat-config.json*", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/agents/*/runtime/state.json", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/agents/*/runtime/matrix/state.json", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/agents/*/runtime/matrix/history-sweep.json", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/agents/*/runtime/matrix/events/*", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/agents/*/runtime/sessions/*", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/shared/tasks/*/meta.json", bucket),
			fmt.Sprintf("arn:aws:s3:::%s/teams/*/shared/tasks/*/meta.json", bucket),
		},
	})
	return s3Policy{
		Version:   "2012-10-17",
		Statement: statements,
	}
}

func (c *MinIOAdminClient) runMCAdmin(ctx context.Context, args ...string) (string, error) {
	fullArgs := append([]string{"admin"}, args...)
	cmd := exec.CommandContext(ctx, c.config.MCBinary, fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("mc admin %s: %w (stderr: %s)",
			strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
