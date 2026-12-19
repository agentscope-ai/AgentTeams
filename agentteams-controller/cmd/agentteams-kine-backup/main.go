// Command agentteams-kine-backup takes a consistent SQLite snapshot of the
// embedded controller's kine database (data/agentteams-controller/agentteams.db)
// before CRD→DB migration. It uses SQLite's VACUUM INTO, then validates the
// snapshot with PRAGMA quick_check and writes a sha256 manifest.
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
	source := flag.String("source", "/data/agentteams-controller/agentteams.db", "kine SQLite database path")
	out := flag.String("out", "", "snapshot output file (default: <source>.snapshot-<timestamp>.db)")
	flag.Parse()
	if strings.TrimSpace(*source) == "" {
		log.Fatal("agentteams-kine-backup: -source is required")
	}
	if _, err := os.Stat(*source); err != nil {
		log.Fatalf("agentteams-kine-backup: source: %v", err)
	}
	if *out == "" {
		*out = fmt.Sprintf("%s.snapshot-%s.db", *source, time.Now().UTC().Format("20060102T150405Z"))
	}
	if _, err := os.Stat(*out); err == nil {
		log.Fatalf("agentteams-kine-backup: output already exists: %s", *out)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		log.Fatalf("agentteams-kine-backup: mkdir: %v", err)
	}
	src, err := sql.Open("sqlite", "file:"+*source+"?mode=ro&_pragma=busy_timeout(30000)")
	if err != nil {
		log.Fatalf("agentteams-kine-backup: open source: %v", err)
	}
	defer src.Close()
	stmt := fmt.Sprintf("VACUUM INTO '%s'", strings.ReplaceAll(*out, "'", "''"))
	if _, err := src.Exec(stmt); err != nil {
		log.Fatalf("agentteams-kine-backup: vacuum into: %v", err)
	}
	snap, err := sql.Open("sqlite", "file:"+*out+"?mode=ro")
	if err != nil {
		log.Fatalf("agentteams-kine-backup: open snapshot: %v", err)
	}
	defer snap.Close()
	var check string
	if err := snap.QueryRow("PRAGMA quick_check").Scan(&check); err != nil {
		log.Fatalf("agentteams-kine-backup: quick_check: %v", err)
	}
	if check != "ok" {
		log.Fatalf("agentteams-kine-backup: snapshot quick_check = %q", check)
	}
	var tables, rows int
	if err := snap.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&tables); err != nil {
		log.Fatalf("agentteams-kine-backup: table count: %v", err)
	}
	if err := snap.QueryRow("SELECT COUNT(*) FROM kine").Scan(&rows); err != nil {
		log.Fatalf("agentteams-kine-backup: kine row count: %v", err)
	}
	sum, size, err := fileSHA256(*out)
	if err != nil {
		log.Fatalf("agentteams-kine-backup: hash: %v", err)
	}
	manifest := map[string]any{
		"source":        *source,
		"snapshot":      *out,
		"createdAt":     time.Now().UTC().Format(time.RFC3339),
		"quickCheck":    check,
		"tables":        tables,
		"kineRows":      rows,
		"sizeBytes":     size,
		"sha256":        sum,
		"sqliteVersion": sqliteVersion(snap),
	}
	data, _ := json.MarshalIndent(manifest, "", "  ")
	manifestPath := strings.TrimSuffix(*out, filepath.Ext(*out)) + ".manifest.json"
	if err := os.WriteFile(manifestPath, append(data, '\n'), 0o644); err != nil {
		log.Fatalf("agentteams-kine-backup: write manifest: %v", err)
	}
	fmt.Printf("snapshot %s (%d bytes, sha256 %s, kine rows %d, quick_check %s)\nmanifest %s\n",
		*out, size, sum, rows, check, manifestPath)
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

func sqliteVersion(db *sql.DB) string {
	var v string
	if err := db.QueryRow("SELECT sqlite_version()").Scan(&v); err != nil {
		return ""
	}
	return v
}
