// Command gen-operations regenerates module operation Skills from the
// single-source catalog manifests (task, resources, ...).
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/operations"
)

func main() {
	module := flag.String("module", "task", "module to generate (task|resources)")
	all := flag.Bool("all", false, "generate every embedded module")
	out := flag.String("out", "", "generated skill path (default skills/<module>-operations/SKILL.md)")
	check := flag.Bool("check", false, "compare without writing (exit 1 on drift)")
	flag.Parse()

	names := []string{*module}
	if *all {
		names = operations.Modules()
	}
	for _, name := range names {
		if err := run(name, *out, *check); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

func run(module, out string, check bool) error {
	catalog, err := operations.LoadModule(module)
	if err != nil {
		return err
	}
	if out == "" {
		out = filepath.Join("skills", module+"-operations", "SKILL.md")
	}
	rendered := catalog.SkillMarkdown()
	if check {
		existing, err := os.ReadFile(out)
		if err != nil {
			return fmt.Errorf("gen-operations: %v", err)
		}
		if !bytes.Equal(existing, rendered) {
			return fmt.Errorf("gen-operations: %s is stale; run go run ./cmd/gen-operations -module %s", out, module)
		}
		fmt.Printf("gen-operations: %s is up to date\n", out)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(out, rendered, 0o644); err != nil {
		return err
	}
	fmt.Printf("gen-operations: wrote %s (%d operations)\n", out, len(catalog.Operations))
	return nil
}
