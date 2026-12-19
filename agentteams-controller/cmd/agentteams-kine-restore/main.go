// Command agentteams-kine-restore restores a SQLite kine snapshot created by
// agentteams-kine-backup. It validates the snapshot, refuses to overwrite a
// live database unless -force is set, writes atomically, and validates the
// restored file with PRAGMA quick_check. The controller must be stopped and
// the target path must be the controller's kine SQLite file.
package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

func main() {
	source := flag.String("snapshot", "", "snapshot file created by agentteams-kine-backup")
	target := flag.String("target", "/data/agentteams-controller/agentteams.db", "target kine SQLite path")
	force := flag.Bool("force", false, "overwrite an existing target database")
	flag.Parse()
	if strings.TrimSpace(*source) == "" || strings.TrimSpace(*target) == "" {
		log.Fatal("agentteams-kine-restore: -snapshot and -target are required")
	}
	if _, err := os.Stat(*source); err != nil {
		log.Fatalf("agentteams-kine-restore: snapshot: %v", err)
	}
	if _, err := os.Stat(*target); err == nil && !*force {
		log.Fatalf("agentteams-kine-restore: target exists; stop the controller and pass -force to replace %s", *target)
	}
	if err := validateDB(*source); err != nil {
		log.Fatalf("agentteams-kine-restore: snapshot: %v", err)
	}
	// Never let a live controller write WAL/SHM beside a half-replaced DB.
	// The operator must stop the controller before running this command.
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(*target + suffix); err == nil {
			log.Fatalf("agentteams-kine-restore: target sidecar exists (%s%s); stop the controller and remove stale sidecars first", *target, suffix)
		}
	}
	if err := os.MkdirAll(filepath.Dir(*target), 0o755); err != nil {
		log.Fatalf("agentteams-kine-restore: mkdir: %v", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(*target), ".agentteams-restore-*.db")
	if err != nil {
		log.Fatalf("agentteams-kine-restore: create temp target: %v", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := copyFile(*source, tmp); err != nil {
		_ = tmp.Close()
		log.Fatalf("agentteams-kine-restore: copy: %v", err)
	}
	if err := tmp.Close(); err != nil {
		log.Fatalf("agentteams-kine-restore: close temp target: %v", err)
	}
	if err := validateDB(tmpPath); err != nil {
		log.Fatalf("agentteams-kine-restore: restored copy: %v", err)
	}
	if err := os.Rename(tmpPath, *target); err != nil {
		log.Fatalf("agentteams-kine-restore: replace target: %v", err)
	}
	sum, size, err := fileSHA256(*target)
	if err != nil {
		log.Fatalf("agentteams-kine-restore: hash target: %v", err)
	}
	manifest := map[string]any{
		"restoredAt": time.Now().UTC().Format(time.RFC3339),
		"snapshot":   *source,
		"target":     *target,
		"sizeBytes":  size,
		"sha256":     sum,
		"quickCheck": "ok",
	}
	data, _ := json.MarshalIndent(manifest, "", "  ")
	manifestPath := strings.TrimSuffix(*target, filepath.Ext(*target)) + ".restore-manifest.json"
	if err := os.WriteFile(manifestPath, append(data, '\n'), 0o644); err != nil {
		log.Fatalf("agentteams-kine-restore: write manifest: %v", err)
	}
	fmt.Printf("restored %s -> %s (%d bytes, sha256 %s, quick_check ok)\nmanifest %s\n",
		*source, *target, size, sum, manifestPath)
}

func validateDB(path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()
	var check string
	if err := db.QueryRow("PRAGMA quick_check").Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return fmt.Errorf("quick_check = %q", check)
	}
	var rows int
	if err := db.QueryRow("SELECT COUNT(*) FROM kine").Scan(&rows); err != nil {
		return fmt.Errorf("kine table: %w", err)
	}
	return nil
}

func copyFile(path string, dst *os.File) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	_, err = io.Copy(dst, src)
	return err
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
