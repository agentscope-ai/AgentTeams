package main

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/spf13/cobra"
)

func createCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a resource",
	}
	cmd.AddCommand(createWorkerCmd())
	cmd.AddCommand(createTeamCmd())
	cmd.AddCommand(createHumanCmd())
	cmd.AddCommand(createManagerCmd())
	return cmd
}

// ---------------------------------------------------------------------------
// create worker
// ---------------------------------------------------------------------------

func createWorkerCmd() *cobra.Command {
	var (
		name                    string
		model                   string
		modelProvider           string
		runtime, subscription   string
		grantRecipient          string
		image                   string
		identity                string
		soul                    string
		soulFile                string
		skills                  string
		packageURI              string
		expose                  string
		outputFmt               string
		waitTimeout             time.Duration
		noWait                  bool
		idleTimeout             string
		llmHeartbeatEnabled     bool
		autonomousChecksEnabled bool
	)

	cmd := &cobra.Command{
		Use:   "worker",
		Short: "Create a Worker",
		Long: `Create a new Worker resource via the controller REST API.

  agt create worker --name alice --model qwen3.6-plus
  agt create worker --name alice --soul-file /path/to/SOUL.md
  agt create worker --name charlie --runtime qwenpaw --expose 8080,3000
  To configure CPU/memory resources, use a YAML manifest and pass it with 'agt apply -f worker.yaml'.
  To configure mcpServers, use a YAML manifest and pass it with 'agt apply -f worker.yaml'.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			if err := validateWorkerName(name); err != nil {
				return err
			}
			profile, err := v1.ResolveProfile(runtime, subscription)
			if err != nil {
				return err
			}
			if grantRecipient != "" && (workerLoginProvider(profile) == "" || !regexp.MustCompile(`^@[^:\s]+:[^\s]+$`).MatchString(grantRecipient) || outputFmt == "json") {
				return fmt.Errorf("--authorize-for requires a subscription runtime, a verified administrator Matrix ID and text output")
			}
			if model == "" && runtime != "" && workerLoginProvider(profile) == "" {
				model = defaultWorkerModel()
			}
			if soulFile != "" {
				data, err := os.ReadFile(soulFile)
				if err != nil {
					return fmt.Errorf("read --soul-file %q: %w", soulFile, err)
				}
				soul = string(data)
			}
			if packageURI != "" {
				var err error
				packageURI, err = expandPackageURI(packageURI)
				if err != nil {
					return err
				}
			}

			req := map[string]interface{}{
				"name":  name,
				"model": model,
			}
			setIfNotEmpty(req, "modelProvider", modelProvider)
			nativeFlagsToRequest(cmd, req)
			setIfNotEmpty(req, "runtime", runtime)
			setIfNotEmpty(req, "subscription", subscription)
			setIfNotEmpty(req, "image", image)
			setIfNotEmpty(req, "identity", identity)
			setIfNotEmpty(req, "soul", soul)
			setIfNotEmpty(req, "package", packageURI)
			if cmd.Flags().Changed("idle-timeout") {
				req["idleTimeout"] = idleTimeout
			}
			if cmd.Flags().Changed("llm-heartbeat-enabled") {
				req["llmHeartbeatEnabled"] = llmHeartbeatEnabled
			}
			if cmd.Flags().Changed("autonomous-checks-enabled") {
				req["autonomousChecksEnabled"] = autonomousChecksEnabled
			}
			if skills != "" {
				req["skills"] = splitCSV(skills)
			}
			if expose != "" {
				ports, err := parseExposePorts(expose)
				if err != nil {
					return err
				}
				req["expose"] = ports
			}

			client := NewAPIClient()
			var createResp map[string]interface{}
			if err := client.createWorker(req, &createResp); err != nil {
				return fmt.Errorf("create worker: %w", err)
			}

			if grantRecipient != "" {
				provider := workerLoginProvider(profile)
				if err := requestCard(cmd, map[string]any{"provider": provider, "name": name, "recipient": grantRecipient}); err != nil {
					return fmt.Errorf("worker/%s created but card unavailable. Do not repeat creation. Retry agt gateway secure-input %s %s with the verified recipient: %w", name, provider, name, err)
				}
				return nil
			}
			// Account setup requires the member to exist before it can become Ready.
			if service, _ := createResp["subscription"].(string); service != "" || subscription != "" {
				if outputFmt == "json" {
					printJSON(createResp)
				} else {
					fmt.Printf("worker/%s create accepted. Authorize in Dashboard → Model Connections.\n", name)
				}
				return nil
			}
			if noWait {
				if outputFmt == "json" {
					printJSON(createResp)
				} else {
					fmt.Printf("worker/%s create accepted (poll `agt get workers -o json` for phase=Running)\n", name)
				}
				return nil
			}

			finalStatus, err := waitForWorkerReady(client, name, waitTimeout)
			if err != nil {
				return err
			}

			if outputFmt == "json" {
				printJSON(finalStatus)
			} else {
				fmt.Printf("worker/%s ready\n", name)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Worker name (required)")
	cmd.Flags().StringVar(&modelProvider, "model-provider", "", "Gateway connection for this model (Manager resolves unique aliases automatically)")
	cmd.Flags().StringVar(&model, "model", "", "LLM model ID (default: $AGENTTEAMS_DEFAULT_MODEL, else qwen3.8-flash)")
	cmd.Flags().StringVar(&grantRecipient, "authorize-for", "", "Return a subscription card only for the verified administrator in your current private chat")
	cmd.Flags().StringVar(&runtime, "runtime", "", "Agent runtime (qwenpaw|codex|antigravity|codex-chatgpt|qwenpaw-chatgpt|deepseek-harness-chatgpt|claudecode|hermes|deepseek-harness|openhuman|copaw|openclaw|pi); OpenClaw is legacy and not recommended")
	cmd.Flags().StringVar(&subscription, "subscription", "", "Account service for the selected Harness (chatgpt, google-ai or qoder)")
	cmd.Flags().StringVar(&image, "image", "", "Container image override")
	cmd.Flags().StringVar(&identity, "identity", "", "Worker identity description")
	cmd.Flags().StringVar(&soul, "soul", "", "Worker SOUL.md content (inline)")
	cmd.Flags().StringVar(&soulFile, "soul-file", "", "Path to SOUL.md file (overrides --soul)")
	if canManageWorkerSkills() {
		cmd.Flags().StringVar(&skills, "skills", "", "Initial list of existing skills, no file upload (comma-separated)")
	}
	cmd.Flags().StringVar(&packageURI, "package", "", "Package URI (nacos://[?authType=...], http://, oss://) or shorthand")
	cmd.Flags().StringVar(&expose, "expose", "", "Comma-separated ports to expose (e.g. 8080,3000)")
	cmd.Flags().StringVarP(&outputFmt, "output", "o", "", "Output format (json)")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 3*time.Minute, "Maximum time to wait for the Worker to report Ready")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "Return immediately after the controller accepts the create request, without polling for Ready")
	cmd.Flags().BoolVar(&autonomousChecksEnabled, "autonomous-checks-enabled", false, "Enable or disable model-driven autonomous checks")
	cmd.Flags().StringVar(&idleTimeout, "idle-timeout", "", "Auto-sleep after an idle duration (e.g. 30m, 2h). Use --idle-timeout= to disable")
	cmd.Flags().BoolVar(&llmHeartbeatEnabled, "llm-heartbeat-enabled", false, "Compatibility alias for autonomous checks")
	addNativeFlags(cmd)
	return cmd
}

func waitForWorkerReady(client *APIClient, name string, timeout time.Duration) (*workerResp, error) {
	deadline := time.Now().Add(timeout)
	last := &workerResp{Name: name, Phase: "Pending"}

	for {
		var resp workerResp
		err := client.DoJSON("GET", "/api/v1/workers/"+name+"/status", nil, &resp)
		if err == nil {
			last = &resp
			switch resp.Phase {
			case "Ready":
				return &resp, nil
			case "Failed":
				return nil, fmt.Errorf("worker/%s failed during startup: %s", name, renderWorkerStatusSummary(&resp))
			}
		} else {
			var apiErr *APIError
			if !isRetryableWorkerStatusError(err, &apiErr) {
				return nil, fmt.Errorf("wait for worker/%s ready: %w", name, err)
			}
		}

		if time.Now().After(deadline) {
			return nil, fmt.Errorf("worker/%s did not become ready within %s (last status: %s)", name, timeout, renderWorkerStatusSummary(last))
		}

		time.Sleep(2 * time.Second)
	}
}

func isRetryableWorkerStatusError(err error, apiErr **APIError) bool {
	if err == nil {
		return false
	}
	typed, ok := err.(*APIError)
	if !ok {
		return false
	}
	if apiErr != nil {
		*apiErr = typed
	}
	return typed.StatusCode == 404 || typed.StatusCode >= 500
}

func renderWorkerStatusSummary(resp *workerResp) string {
	if resp == nil {
		return "unknown"
	}

	parts := []string{}
	if phase := strings.TrimSpace(resp.Phase); phase != "" {
		parts = append(parts, "phase="+phase)
	}
	if state := strings.TrimSpace(resp.ContainerState); state != "" {
		parts = append(parts, "state="+state)
	}
	if msg := strings.TrimSpace(resp.Message); msg != "" {
		parts = append(parts, "message="+msg)
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, ", ")
}

// ---------------------------------------------------------------------------
// create team
// ---------------------------------------------------------------------------

func createTeamCmd() *cobra.Command {
	var (
		name                  string
		teamName              string
		leaderName            string
		leaderHeartbeatEvery  string
		workers               string
		description           string
		adminName             string
		adminMatrixID         string
		peerMentions          bool
		allowLeaderPromptEdit bool
	)

	cmd := &cobra.Command{
		Use:   "team",
		Short: "Create a Team",
		Long: `Create a new Team resource that references existing Worker resources.

  agt create team --name alpha --admin alice-admin --leader-name alpha-lead
  agt create team --name alpha --admin alice-admin --leader-name alpha-lead --workers alice,bob

Create or update each Worker separately to configure its model, runtime, image,
resources, skills, and lifecycle state.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			if leaderName == "" {
				return fmt.Errorf("--leader-name is required")
			}

			adminName = strings.TrimSpace(adminName)
			if adminName == "" {
				return fmt.Errorf("--admin is required (existing Human resource name)")
			}

			workerMembers := []interface{}{
				map[string]interface{}{"name": leaderName, "role": "team_leader"},
			}
			if workers != "" {
				for _, w := range splitCSV(workers) {
					workerMembers = append(workerMembers, map[string]interface{}{"name": w, "role": "worker"})
				}
			}

			req := map[string]interface{}{
				"name":          name,
				"workerMembers": workerMembers,
			}
			setIfNotEmpty(req, "teamName", teamName)
			setIfNotEmpty(req, "description", description)
			setIfNotEmpty(req, "heartbeatEvery", leaderHeartbeatEvery)
			req["admin"] = map[string]interface{}{"name": adminName, "matrixUserId": adminMatrixID}
			req["peerMentions"] = peerMentions
			if cmd.Flags().Changed("allow-leader-prompt-edit") {
				req["allowLeaderPromptEdit"] = allowLeaderPromptEdit
			}

			client := NewAPIClient()
			var resp map[string]interface{}
			if err := client.DoJSON("POST", "/api/v1/teams", req, &resp); err != nil {
				return fmt.Errorf("create team: %w", err)
			}
			fmt.Printf("team/%s created\n", name)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Team name (required)")
	cmd.Flags().StringVar(&teamName, "team-name", "", "Runtime/storage team name (defaults to --name)")
	cmd.Flags().StringVar(&leaderName, "leader-name", "", "Leader worker name (required)")
	cmd.Flags().StringVar(&leaderHeartbeatEvery, "leader-heartbeat-every", "", "Leader heartbeat interval (e.g. 30m)")
	cmd.Flags().StringVar(&workers, "workers", "", "Comma-separated existing Worker resource names")
	cmd.Flags().StringVar(&description, "description", "", "Team description")
	cmd.Flags().StringVar(&adminName, "admin", "", "Existing Human resource used as Team Admin (required)")
	cmd.Flags().StringVar(&adminMatrixID, "admin-matrix-id", "", "Expected Matrix user ID for the Team Admin")
	cmd.Flags().BoolVar(&peerMentions, "peer-mentions", true, "Allow Team Workers to mention peers")
	cmd.Flags().BoolVar(&allowLeaderPromptEdit, "allow-leader-prompt-edit", false, "Allow authorized requests for the Leader to edit its own or a team Worker's prompt")
	return cmd
}

// ---------------------------------------------------------------------------
// create human
// ---------------------------------------------------------------------------

func createHumanCmd() *cobra.Command {
	var (
		name              string
		displayName       string
		email             string
		permissionLevel   int
		accessibleTeams   string
		accessibleWorkers string
		note              string
	)

	cmd := &cobra.Command{
		Use:   "human",
		Short: "Create a Human user",
		Long: `Create a new Human resource (Matrix account + room access).

  agt create human --name bob --display-name "Bob Chen"
  agt create human --name alice --display-name "Alice" --email alice@example.com --permission-level 2`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			if displayName == "" {
				return fmt.Errorf("--display-name is required")
			}
			if permissionLevel < 1 || permissionLevel > 3 {
				return fmt.Errorf("--permission-level must be 1 (Admin), 2 (Team-scoped), or 3 (Worker-only)")
			}

			req := map[string]interface{}{
				"name":            name,
				"displayName":     displayName,
				"permissionLevel": permissionLevel,
			}
			setIfNotEmpty(req, "email", email)
			setIfNotEmpty(req, "note", note)
			if accessibleTeams != "" {
				req["accessibleTeams"] = splitCSV(accessibleTeams)
			}
			if accessibleWorkers != "" {
				req["accessibleWorkers"] = splitCSV(accessibleWorkers)
			}

			client := NewAPIClient()
			var resp map[string]interface{}
			if err := client.DoJSON("POST", "/api/v1/humans", req, &resp); err != nil {
				return fmt.Errorf("create human: %w", err)
			}
			fmt.Printf("human/%s created\n", name)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Human username (required)")
	cmd.Flags().StringVar(&displayName, "display-name", "", "Display name (required)")
	cmd.Flags().StringVar(&email, "email", "", "Email address")
	cmd.Flags().IntVar(&permissionLevel, "permission-level", 3, "Permission level: 1=Admin, 2=Team-scoped, 3=Worker-only")
	cmd.Flags().StringVar(&accessibleTeams, "accessible-teams", "", "Comma-separated team names")
	cmd.Flags().StringVar(&accessibleWorkers, "accessible-workers", "", "Comma-separated worker names")
	cmd.Flags().StringVar(&note, "note", "", "Note for the Human user")
	return cmd
}

// ---------------------------------------------------------------------------
// create manager
// ---------------------------------------------------------------------------

func createManagerCmd() *cobra.Command {
	var (
		name                  string
		model                 string
		runtime, subscription string
		image                 string
		soul                  string
	)

	cmd := &cobra.Command{
		Use:   "manager",
		Short: "Create a Manager agent",
		Long: `Create a new Manager resource.

  agt create manager --name default --model qwen3.6-plus
  agt create manager --name default --model claude-sonnet-4-6 --runtime qwenpaw
  To configure CPU/memory resources, use a YAML manifest and pass it with 'agt apply -f manager.yaml'.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name is required")
			}
			if model == "" && subscription == "" {
				return fmt.Errorf("--model is required")
			}

			req := map[string]interface{}{
				"name":  name,
				"model": model,
			}
			nativeFlagsToRequest(cmd, req)
			setIfNotEmpty(req, "runtime", runtime)
			setIfNotEmpty(req, "subscription", subscription)
			setIfNotEmpty(req, "image", image)
			setIfNotEmpty(req, "soul", soul)

			client := NewAPIClient()
			var resp map[string]interface{}
			if err := client.DoJSON("POST", "/api/v1/managers", req, &resp); err != nil {
				return fmt.Errorf("create manager: %w", err)
			}
			fmt.Printf("manager/%s created\n", name)
			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", "", "Manager name (required)")
	cmd.Flags().StringVar(&model, "model", "", "LLM model ID (required except for native subscriptions)")
	cmd.Flags().StringVar(&runtime, "runtime", "", "Agent runtime (openclaw|copaw|qwenpaw|hermes|deepseek-harness|openhuman|codex|antigravity|claudecode)")
	cmd.Flags().StringVar(&subscription, "subscription", "", "Account service for the selected Harness (chatgpt, google-ai or qoder)")
	cmd.Flags().StringVar(&image, "image", "", "Container image override")
	cmd.Flags().StringVar(&soul, "soul", "", "Manager SOUL.md content")
	addNativeFlags(cmd)
	return cmd
}

// ---------------------------------------------------------------------------
// Helpers (migrated from old main.go)
// ---------------------------------------------------------------------------

var workerNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// defaultWorkerModel returns the model ID to use when a CLI flag does not
// specify --model. It prefers the install-time configured model
// (AGENTTEAMS_DEFAULT_MODEL, propagated by the controller into both the manager
// and worker containers via WorkerEnvBuilder); only when the env var is unset
// does it fall back to the "qwen3.6-plus" default. Without this
// fallback every `agt create worker` / `agt apply worker` invoked by the
// Manager Agent would silently override the admin's install-time model choice.
func defaultWorkerModel() string {
	if m := strings.TrimSpace(os.Getenv("AGENTTEAMS_DEFAULT_MODEL")); m != "" {
		return m
	}
	return "qwen3.6-plus"
}

func validateWorkerName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("invalid worker name: name is required")
	}
	if !workerNamePattern.MatchString(name) {
		return fmt.Errorf("invalid worker name %q: must start with a lowercase letter or digit and contain only lowercase letters, digits, and hyphens", name)
	}
	return v1.ValidateNewWorkerIdentity(name, "")
}

func expandPackageURI(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "://") {
		return raw, nil
	}

	base := strings.TrimSpace(os.Getenv("AGENTTEAMS_NACOS_REGISTRY_URI"))
	if base == "" {
		return "", fmt.Errorf("package shorthand requires AGENTTEAMS_NACOS_REGISTRY_URI or a full package URI")
	}
	if !strings.HasPrefix(base, "nacos://") {
		return "", fmt.Errorf("invalid AGENTTEAMS_NACOS_REGISTRY_URI %q: must start with nacos://", base)
	}
	base = strings.TrimRight(base, "/")
	if base == "nacos:" || base == "nacos:/" || base == "nacos://" {
		return "", fmt.Errorf("invalid AGENTTEAMS_NACOS_REGISTRY_URI %q: missing host/namespace", base)
	}

	parts := strings.Split(raw, "/")
	encoded := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return "", fmt.Errorf("invalid package shorthand %q: empty path segment", raw)
		}
		encoded = append(encoded, url.PathEscape(part))
	}

	return base + "/" + strings.Join(encoded, "/"), nil
}

func splitCSV(s string) []string {
	var result []string
	for _, item := range strings.Split(s, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			result = append(result, item)
		}
	}
	return result
}

func parseExposePorts(s string) ([]map[string]interface{}, error) {
	if strings.TrimSpace(s) == "" {
		return nil, fmt.Errorf("--expose requires at least one port")
	}

	values := strings.Split(s, ",")
	ports := make([]map[string]interface{}, 0, len(values))
	seen := make(map[int]struct{}, len(values))
	for _, raw := range values {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil, fmt.Errorf("invalid --expose value %q: port entries must not be empty", s)
		}
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 65535 {
			return nil, fmt.Errorf("invalid --expose port %q: must be an integer between 1 and 65535", raw)
		}
		if _, exists := seen[value]; exists {
			return nil, fmt.Errorf("duplicate --expose port %d", value)
		}
		seen[value] = struct{}{}
		port := map[string]interface{}{"port": value}
		ports = append(ports, port)
	}
	return ports, nil
}

func setIfNotEmpty(m map[string]interface{}, key, value string) {
	if value != "" {
		m[key] = value
	}
}

func workerLoginProvider(runtime string) string {
	switch runtime {
	case "antigravity":
		return "antigravity-worker"
	case "codex-chatgpt":
		return "chatgpt-worker"
	case "qwenpaw-chatgpt", "deepseek-harness-chatgpt", "qoder-subscription":
		return runtime + "-worker"
	}
	return ""
}
