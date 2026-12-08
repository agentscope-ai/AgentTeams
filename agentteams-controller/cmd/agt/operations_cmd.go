package main

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
)

// operationsCatalog is the subset of GET /api/v1/operations the CLI needs.
type operationsCatalog struct {
	Version    string           `json:"version"`
	Module     string           `json:"module"`
	Operations []map[string]any `json:"operations"`
}

func fetchOperationsCatalog() (*operationsCatalog, error) {
	client := NewAPIClient()
	var resp operationsCatalog
	if err := client.DoJSON("GET", "/api/v1/operations", nil, &resp); err != nil {
		return nil, fmt.Errorf("operations catalog: %w", err)
	}
	return &resp, nil
}

func findOperation(catalog *operationsCatalog, name string) (map[string]any, error) {
	for _, op := range catalog.Operations {
		if fmt.Sprint(op["name"]) == name {
			return op, nil
		}
	}
	return nil, fmt.Errorf("operation %q not found (run: agt operations list)", name)
}

func operationsForGroup(catalog *operationsCatalog, group string) []map[string]any {
	if group == "" {
		return catalog.Operations
	}
	var out []map[string]any
	for _, op := range catalog.Operations {
		if fmt.Sprint(op["group"]) == group {
			out = append(out, op)
		}
	}
	return out
}

func operationsCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "operations",
		Short: "List, describe and run catalog operations (single source for HTTP/CLI/Skill)",
	}
	var group string
	list := &cobra.Command{
		Use:   "list",
		Short: "List catalog operations",
		RunE: func(cmd *cobra.Command, args []string) error {
			catalog, err := fetchOperationsCatalog()
			if err != nil {
				return err
			}
			ops := operationsForGroup(catalog, group)
			if output == "json" {
				printJSON(map[string]any{"version": catalog.Version, "module": catalog.Module, "operations": ops})
				return nil
			}
			fmt.Printf("catalog %s/%s: %d operations\n", catalog.Module, catalog.Version, len(ops))
			for _, op := range ops {
				fmt.Printf("  %-28s %-6s %s\n", fmt.Sprint(op["name"]), fmt.Sprint(op["method"]), fmt.Sprint(op["path"]))
			}
			return nil
		},
	}
	list.Flags().StringVarP(&output, "output", "o", "", "Output format (json)")
	list.Flags().StringVar(&group, "group", "", "Only operations in this group")

	describe := &cobra.Command{
		Use:   "describe <name>",
		Short: "Describe one catalog operation (method, path, parameters)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			catalog, err := fetchOperationsCatalog()
			if err != nil {
				return err
			}
			op, err := findOperation(catalog, args[0])
			if err != nil {
				return err
			}
			if output == "json" {
				printJSON(op)
				return nil
			}
			fmt.Printf("%s  %s %s\n", op["name"], op["method"], op["path"])
			if desc := fmt.Sprint(op["description"]); desc != "" {
				fmt.Printf("  %s\n", desc)
			}
			params, _ := op["params"].([]any)
			if len(params) > 0 {
				fmt.Println("  parameters:")
				for _, raw := range params {
					p, _ := raw.(map[string]any)
					req := ""
					if b, _ := p["required"].(bool); b {
						req = " (required)"
					}
					fmt.Printf("    %-16s %-6s%s - %s\n", fmt.Sprint(p["name"]), fmt.Sprint(p["in"]), req, fmt.Sprint(p["description"]))
				}
			}
			return nil
		},
	}
	describe.Flags().StringVarP(&output, "output", "o", "", "Output format (json)")

	var pathFlags, queryFlags []string
	var rawBody string
	run := &cobra.Command{
		Use:   "run <name>",
		Short: "Run one catalog operation through the controller gateway",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			catalog, err := fetchOperationsCatalog()
			if err != nil {
				return err
			}
			op, err := findOperation(catalog, args[0])
			if err != nil {
				return err
			}
			pathVals, err := parseKVFlags(pathFlags)
			if err != nil {
				return fmt.Errorf("--path: %w", err)
			}
			queryVals, err := parseKVFlags(queryFlags)
			if err != nil {
				return fmt.Errorf("--query: %w", err)
			}
			fullPath, err := resolveOperationPath(fmt.Sprint(op["path"]), pathVals, queryVals)
			if err != nil {
				return err
			}
			var body any
			if rawBody != "" {
				if err := json.Unmarshal([]byte(rawBody), &body); err != nil {
					return fmt.Errorf("--body is not valid JSON: %w", err)
				}
			}
			var result any
			if err := NewAPIClient().DoJSON(fmt.Sprint(op["method"]), fullPath, body, &result); err != nil {
				return err
			}
			printJSON(result)
			return nil
		},
	}
	run.Flags().StringArrayVar(&pathFlags, "path", nil, "Path parameter as key=value (repeatable)")
	run.Flags().StringArrayVar(&queryFlags, "query", nil, "Query parameter as key=value (repeatable)")
	run.Flags().StringVar(&rawBody, "body", "", "JSON request body")

	cmd.AddCommand(list, describe, run)
	return cmd
}
