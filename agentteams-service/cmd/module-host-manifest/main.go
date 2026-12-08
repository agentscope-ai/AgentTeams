// Command module-host-manifest converts an unpacked module bundle into the
// host loader's manifest (MFGraph M1.0a W1): it generates files[] from the
// unpacked bytes, checks the release sha256sums.txt/BUILDINFO, writes
// host-manifest.json next to (or outside) the bundle and signs it with the
// platform ed25519 key as bundle.sig in the bundle directory.
//
// The module bundle itself is never modified: the source manifest.json,
// BUILDINFO and files stay byte-for-byte as shipped.
//
// usage:
//
//	module-host-manifest -bundle DIR -channel alpha //	  [-sums sha256sums.txt] [-buildinfo BUILDINFO.txt] [-archive bundle.tar.zst] //	  [-key ed25519.priv | -key-dir keys] [-out DIR]
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("module-host-manifest", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	bundle := fs.String("bundle", "", "unpacked module bundle directory (requires manifest.json)")
	channel := fs.String("channel", "alpha", "host channel recorded in the manifest")
	sums := fs.String("sums", "", "release sha256sums.txt (release hard gate when set)")
	buildinfo := fs.String("buildinfo", "", "release BUILDINFO file (module/version/commit)")
	archive := fs.String("archive", "", "release archive covered by sha256sums.txt")
	key := fs.String("key", "", "ed25519 private key seed file (base64); empty = unsigned")
	keyDir := fs.String("key-dir", "", "directory containing ed25519.priv (sign-bundle -keygen layout)")
	out := fs.String("out", "", "directory for host-manifest.json (default: bundle dir)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *bundle == "" {
		fmt.Fprintln(os.Stderr, "module-host-manifest: -bundle is required")
		return 2
	}
	opts := module.HostManifestOptions{
		BundleDir:      *bundle,
		SHA256SumsPath: *sums,
		BuildInfoPath:  *buildinfo,
		ArchivePath:    *archive,
		Channel:        *channel,
		OutputDir:      *out,
	}
	keyPath := *key
	if keyPath == "" && *keyDir != "" {
		keyPath = filepath.Join(*keyDir, "ed25519.priv")
	}
	if keyPath != "" {
		priv, err := module.LoadPrivateKey(keyPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "module-host-manifest:", err)
			return 1
		}
		opts.PrivateKey = priv
	}
	res, err := module.WriteHostManifest(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "module-host-manifest:", err)
		return 1
	}
	hostSHA, err := module.FileSHA256(res.ManifestPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "module-host-manifest:", err)
		return 1
	}
	sigPath := res.SignaturePath
	if sigPath == "" {
		sigPath = "(unsigned)"
	}
	fmt.Printf("module=%s\n", res.Manifest.Module)
	fmt.Printf("version=%s\n", res.Manifest.Version)
	fmt.Printf("channel=%s\n", res.Manifest.Channel)
	fmt.Printf("files=%d\n", len(res.Manifest.Files))
	fmt.Printf("digest=%s\n", res.Manifest.Digest())
	fmt.Printf("host_manifest=%s\n", res.ManifestPath)
	fmt.Printf("host_manifest_sha256=%s\n", hostSHA)
	fmt.Printf("bundle_sig=%s\n", sigPath)
	if archiveSHA := res.ArchiveSHA256; archiveSHA != "" {
		fmt.Printf("archive_sha256=%s\n", archiveSHA)
	}
	fmt.Printf("verified_sums=%d\n", len(res.VerifiedSums))
	fmt.Printf("unverified_sums=%d\n", len(res.UnverifiedSums))
	return 0
}
