// Command verify-bundle checks a module bundle manifest against its files and,
// with -pubkey, its ed25519 signature (bundle.sig next to the manifest).
// usage: go run ./scripts/verify-bundle [-pubkey KEY] <manifest.json> <bundle-dir>
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
)

func main() {
	pubKeyPath := flag.String("pubkey", "", "ed25519 public key file; requires bundle.sig")
	flag.Parse()
	args := flag.Args()
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: verify-bundle [-pubkey KEY] <manifest.json> <bundle-dir>")
		os.Exit(2)
	}
	man, raw, err := module.LoadManifestBytes(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "verify-bundle:", err)
		os.Exit(1)
	}
	if *pubKeyPath != "" {
		pub, err := module.LoadPublicKey(*pubKeyPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "verify-bundle:", err)
			os.Exit(1)
		}
		sig, err := os.ReadFile(filepath.Join(args[1], "bundle.sig"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "verify-bundle: missing bundle.sig")
			os.Exit(1)
		}
		if err := module.VerifyManifestSignature(pub, raw, string(sig)); err != nil {
			fmt.Fprintln(os.Stderr, "verify-bundle:", err)
			os.Exit(1)
		}
	}
	if err := man.Verify(args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "verify-bundle:", err)
		os.Exit(1)
	}
	fmt.Printf("ok %s %s (%d files, signed=%v)\n", man.Module, man.Version, len(man.Files), *pubKeyPath != "")
}
