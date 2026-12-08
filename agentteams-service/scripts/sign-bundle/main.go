// Command sign-bundle generates a signing keypair or signs a bundle manifest.
// usage: sign-bundle -keygen -key-dir DIR
//
//	sign-bundle -key-dir DIR -manifest PATH
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
)

func main() {
	keygen := flag.Bool("keygen", false, "generate a keypair in -key-dir")
	keyDir := flag.String("key-dir", "keys", "directory for ed25519 keys")
	manifest := flag.String("manifest", "", "manifest to sign")
	flag.Parse()

	if *keygen {
		pub, priv, err := module.GenerateKeypair()
		if err != nil {
			fmt.Fprintln(os.Stderr, "sign-bundle:", err)
			os.Exit(1)
		}
		if err := module.WriteKeypair(*keyDir, pub, priv); err != nil {
			fmt.Fprintln(os.Stderr, "sign-bundle:", err)
			os.Exit(1)
		}
		fmt.Printf("keys written to %s\n", *keyDir)
		return
	}
	if *manifest == "" {
		fmt.Fprintln(os.Stderr, "usage: sign-bundle -key-dir DIR -manifest PATH")
		os.Exit(2)
	}
	priv, err := module.LoadPrivateKey(filepath.Join(*keyDir, "ed25519.priv"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "sign-bundle:", err)
		os.Exit(1)
	}
	raw, err := os.ReadFile(*manifest)
	if err != nil {
		fmt.Fprintln(os.Stderr, "sign-bundle:", err)
		os.Exit(1)
	}
	sig := module.SignManifest(priv, raw)
	sigPath := filepath.Join(filepath.Dir(*manifest), "bundle.sig")
	if err := os.WriteFile(sigPath, []byte(sig+"\n"), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "sign-bundle:", err)
		os.Exit(1)
	}
	fmt.Printf("signed %s -> %s\n", *manifest, sigPath)
}
