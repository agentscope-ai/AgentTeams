package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

func gatewayCmd() *cobra.Command {
	root := &cobra.Command{Use: "gateway", Short: "Manage gateway model and MCP assets before assigning them to Agents"}
	root.AddCommand(secureInputCmd(), nativeModelsCmd(), workerAPICmd())
	for _, kind := range []string{"models", "mcps"} {
		kind := kind
		group := &cobra.Command{Use: kind, Short: "Manage " + kind + " through Controller"}
		actions := []string{"capabilities", "list", "get", "save", "bind", "verify"}
		if kind == "mcps" {
			actions = []string{"capabilities", "list", "get", "save", "bind", "unbind", "authorize", "verify", "call", "delete", "import"}
		}
		for _, action := range actions {
			action := action
			var file, worker, provider, model, tool, arguments string
			var update bool
			command := &cobra.Command{Use: action + " [name]", Short: action + " gateway " + kind, Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
				body := map[string]any{"action": action}
				if len(args) > 0 {
					body["name"] = args[0]
				}
				if worker != "" {
					if err := validateWorkerName(worker); err != nil {
						return err
					}
					body["worker"] = worker
				}
				if provider != "" {
					body["provider"] = provider
				}
				if model != "" {
					body["model"] = model
				}
				if tool != "" {
					body["tool"] = tool
				}
				if update {
					body["update"] = true
				}
				if arguments != "" {
					var value map[string]any
					if json.Unmarshal([]byte(arguments), &value) != nil || value == nil {
						return fmt.Errorf("--arguments must be a JSON object")
					}
					body["arguments"] = value
				}
				if file != "" {
					data, err := os.ReadFile(file)
					if err != nil {
						return err
					}
					if action == "import" {
						body["content"] = string(data)
					} else {
						var value any
						if err := yaml.Unmarshal(data, &value); err != nil {
							return fmt.Errorf("invalid YAML/JSON input: %w", err)
						}
						field := "input"
						if action == "authorize" {
							field = "workers"
						}
						body[field] = value
					}
				}
				if (action == "save" || action == "import" || action == "authorize") && file == "" {
					return fmt.Errorf("%s requires -f FILE", action)
				}
				api := NewAPIClient()
				api.HTTPClient.Timeout = 90 * time.Second
				var result any
				path := "/api/v1/gateway/assets/" + kind
				if action == "verify" && worker != "" {
					path = "/api/v1/workers/" + worker + "/gateway-probe"
					body = map[string]any{"kind": strings.TrimSuffix(kind, "s")}
					if len(args) > 0 {
						body["server"] = args[0]
					}
				}
				if kind == "models" && action == "bind" && worker != "" && model != "" && provider != "" {
					if err := api.preflightWorkerSwitch(worker, body, "provider"); err != nil {
						return err
					}
				}
				if err := api.DoJSON("POST", path, body, &result); err != nil {
					return err
				}
				if action == "verify" && kind == "models" && worker != "" {
					cmd.SilenceUsage = true
					receipt, _ := result.(map[string]any)
					if receipt["status"] == "pending" {
						report, err := api.waitWorkerModel(cmd.Context(), worker, receipt)
						if err != nil {
							return err
						}
						result = report
					} else if _, ok := receipt["success"].(bool); !ok {
						return fmt.Errorf("worker/%s model verification returned no result", worker)
					}
				}
				data, err := json.MarshalIndent(result, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), string(data))
				if result, ok := result.(map[string]any); ok && result["success"] == false {
					if action == "verify" && kind == "models" && worker == "" {
						cmd.SilenceUsage = true
						return fmt.Errorf("model connection verification failed at the gateway. Report the failed check and stop. Do not infer a cause, change the connection, or request credentials in chat")
					}
					return fmt.Errorf("gateway operation did not succeed; inspect the result and retry, do not bypass permissions via Agent CR")
				}
				return nil
			}}
			command.Flags().StringVarP(&file, "file", "f", "", "YAML/JSON asset input; Worker array for authorize; OpenAPI file for import")
			command.Flags().StringVar(&worker, "worker", "", "Target Worker CR name (verify uses its saved gateway identity)")
			command.Flags().StringVar(&provider, "provider", "", "Model provider to bind")
			command.Flags().StringVar(&model, "model", "", "Model alias to bind or probe")
			command.Flags().StringVar(&tool, "tool", "", "MCP tool to call explicitly")
			command.Flags().StringVar(&arguments, "arguments", "", "MCP tool arguments as JSON")
			command.Flags().BoolVar(&update, "update", false, "Update an existing model provider and synchronize its managed route")
			group.AddCommand(command)
		}
		root.AddCommand(group)
	}
	return root
}

func secureInputCmd() *cobra.Command {
	var recipient, model, field, title, description, label, placeholder, submitLabel string
	cmd := &cobra.Command{
		Use:   "secure-input <qwenpaw-chatgpt-worker|deepseek-harness-chatgpt-worker|qoder-subscription-worker|chatgpt-worker|chatgpt-manager|antigravity-worker|antigravity-manager|model-key|mcp-header|agent-env|bailian|openai|github|mcp> <target-name>",
		Short: "Request a private Dashboard credential card for a Matrix administrator",
		Long:  "Infer the target from the administrator request. Use model-key for an existing token-based model connection, mcp-header --field HEADER for a managed HTTP MCP, or agent-env --field VARIABLE for a Worker. Use chatgpt-manager or chatgpt-worker for a Codex ChatGPT subscription. For an existing Antigravity member use antigravity-manager or antigravity-worker with its resource name. Never pass the secret here.",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			spec := map[string]any{
				"recipient": recipient, "provider": args[0], "name": args[1], "model": model,
				"display": map[string]string{
					"title": title, "description": description, "label": label, "placeholder": placeholder, "submitLabel": submitLabel,
				},
			}
			if field != "" {
				spec["field"] = field
			}
			return requestCard(cmd, spec)
		},
	}
	cmd.Flags().StringVar(&field, "field", "", "MCP request header or Worker environment variable name (never its value)")
	cmd.Flags().StringVar(&recipient, "recipient", "", "Verified Matrix ID of requesting administrator")
	cmd.Flags().StringVar(&model, "model", "", "Required upstream model ID for model connections")
	cmd.Flags().StringVar(&title, "title", "", "Card title")
	cmd.Flags().StringVar(&description, "description", "", "Explain what the credential is for")
	cmd.Flags().StringVar(&label, "label", "", "Secret field label")
	cmd.Flags().StringVar(&placeholder, "placeholder", "", "Hint for the empty secret field")
	cmd.Flags().StringVar(&submitLabel, "submit-label", "", "Submit button text")
	_ = cmd.MarkFlagRequired("recipient")
	return cmd
}

func requestCard(cmd *cobra.Command, spec map[string]any) error {
	path := "/api/v1/secure-inputs"
	workerLogin := spec["provider"] == "qoder-subscription-worker" || spec["provider"] == "qwenpaw-chatgpt-worker" || spec["provider"] == "deepseek-harness-chatgpt-worker" || spec["provider"] == "chatgpt-worker" || spec["provider"] == "antigravity-worker"
	if workerLogin {
		path += "?waitForLogin=true"
	}
	var result struct {
		ID string `json:"id"`
	}
	// A cold image pull can span several controller wait windows. Retry only
	// a confirmed unavailable service, never an ambiguous network error.
	client := NewAPIClient()
	for attempt := 1; ; attempt++ {
		err := client.DoJSON("POST", path, spec, &result)
		if err == nil {
			break
		}
		api, ok := err.(*APIError)
		if !workerLogin || !ok || api.StatusCode != 503 || attempt >= 3 {
			return err
		}
		if err := cmd.Context().Err(); err != nil {
			return err
		}
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(result.ID) {
		return fmt.Errorf("invalid secure input response")
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "Request created but not delivered. To display the card, reply with ONLY the next line in this private Manager chat, without Markdown or explanation:")
	fmt.Fprintf(cmd.OutOrStdout(), "[secure_input:%s]\n", result.ID)
	return nil
}
