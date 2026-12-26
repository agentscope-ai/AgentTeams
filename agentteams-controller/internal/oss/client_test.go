package oss

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// decodeAWSChunked decodes the minimal aws-chunked framing minio-go signs
// single-part uploads with: "<hex-size>;chunk-signature=...\r\n<data>\r\n"
// per chunk, ending in a zero-size terminator chunk. Real S3-compatible
// backends (MinIO, RustFS) decode it transparently — this is the standard
// S3 streaming signature, not a test artifact.
func decodeAWSChunked(r io.Reader) ([]byte, error) {
	br := bufio.NewReader(r)
	var out []byte
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		sizePart := strings.TrimSpace(line)
		if i := strings.IndexByte(sizePart, ';'); i >= 0 {
			sizePart = sizePart[:i]
		}
		n, err := strconv.ParseUint(sizePart, 16, 64)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return out, nil
		}
		chunk := make([]byte, n)
		if _, err := io.ReadFull(br, chunk); err != nil {
			return nil, err
		}
		out = append(out, chunk...)
		if _, err := br.ReadString('\n'); err != nil {
			return nil, err // the CRLF after the chunk data
		}
	}
}

func TestMinIOClient_FullPath(t *testing.T) {
	c := NewMinIOClient(Config{
		StoragePrefix: "agentteams/agentteams-storage",
	})

	got := c.fullPath("agents/worker-1/openclaw.json")
	want := "agentteams/agentteams-storage/agents/worker-1/openclaw.json"
	if got != want {
		t.Errorf("fullPath = %q, want %q", got, want)
	}
}

func TestMinIOClient_FullPathNoLeadingSlash(t *testing.T) {
	c := NewMinIOClient(Config{
		StoragePrefix: "agentteams/agentteams-storage",
	})

	got := c.fullPath("/agents/worker-1/file.txt")
	want := "agentteams/agentteams-storage/agents/worker-1/file.txt"
	if got != want {
		t.Errorf("fullPath with leading slash = %q, want %q", got, want)
	}
}

// TestMinIOClient_PutObjectStreamsToS3 pins the SDK put path: the bytes go
// straight to a single PUT against the bucket with the mc era's stored
// content type (application/octet-stream — the temp file's .tmp extension
// mapped to nothing better). No temp file and no process spawn sit between
// the caller and the wire; this test is the contract that keeps it that way.
func TestMinIOClient_PutObjectStreamsToS3(t *testing.T) {
	const payload = "agentteams-keep" // 15 bytes: hex chunk size 0xf
	var (
		putPath    string
		putCT      string
		rawPutBody []byte
		putBody    []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			// The one-time bucket region lookup the SDK makes per client.
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></LocationConstraint>`))
			return
		}
		if r.Method != http.MethodPut {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		putPath = r.URL.Path
		putCT = r.Header.Get("Content-Type")
		rawPutBody, _ = io.ReadAll(r.Body)
		putBody, _ = decodeAWSChunked(bytes.NewReader(rawPutBody))
		w.Header().Set("ETag", `"00000000000000000000000000000000"`)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewMinIOClient(Config{
		Endpoint:  srv.URL,
		AccessKey: "access-key",
		SecretKey: "secret-key",
		Bucket:    "agentteams-storage",
	})
	if err := c.PutObject(t.Context(), "agents/worker-1/.agentteams-keep", []byte(payload)); err != nil {
		t.Fatalf("PutObject failed: %v", err)
	}
	if putPath != "/agentteams-storage/agents/worker-1/.agentteams-keep" {
		t.Fatalf("PUT path = %q, want the bucket-relative key", putPath)
	}
	if putCT != "application/octet-stream" {
		t.Fatalf("Content-Type = %q, want application/octet-stream (the mc .tmp default)", putCT)
	}
	// The SDK signs single-part uploads with the standard S3 streaming
	// signature: one 0xf chunk carrying the payload, then the terminator.
	if !strings.HasPrefix(string(rawPutBody), "f;chunk-signature=") {
		t.Fatalf("raw PUT body = %q, want the aws-chunked single-part framing", rawPutBody)
	}
	if string(putBody) != payload {
		t.Fatalf("decoded PUT body = %q, want the payload verbatim", putBody)
	}
}

func TestMinIOClient_MirrorPassesOverwriteAndRemove(t *testing.T) {
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	mcPath := filepath.Join(dir, "mc")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$MC_ARGS_FILE\"\n"
	if err := os.WriteFile(mcPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MC_ARGS_FILE", argsPath)

	c := NewMinIOClient(Config{
		MCBinary:      mcPath,
		StoragePrefix: "agentteams/agentteams-storage",
	})
	if err := c.Mirror(t.Context(), "teams/t1/skills/skill-a/", "agents/w1/skills/skill-a/", MirrorOptions{Overwrite: true, Remove: true}); err != nil {
		t.Fatalf("Mirror failed: %v", err)
	}

	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(args)
	if !strings.HasPrefix(got, "mirror ") {
		t.Fatalf("mc args = %q, want the mirror invocation", got)
	}
	if !strings.Contains(got, "--overwrite") || !strings.Contains(got, "--remove") {
		t.Fatalf("mc args = %q, want both --overwrite and --remove", got)
	}
}

func TestMinIOAdminClient_BuildWorkerPolicy(t *testing.T) {
	c := NewMinIOAdminClient(Config{Bucket: "agentteams-storage"})

	policy := c.buildWorkerPolicy("worker-1", "agentteams-storage", "team-dev", false, false)

	if policy.Version != "2012-10-17" {
		t.Errorf("Version = %q", policy.Version)
	}
	if len(policy.Statement) != 5 {
		t.Fatalf("expected 5 statements, got %d", len(policy.Statement))
	}

	locationStmt := policy.Statement[0]
	if !stringSliceContains(locationStmt.Action, "s3:GetBucketLocation") {
		t.Errorf("expected bucket location action in bucket statement: %v", locationStmt.Action)
	}
	if len(locationStmt.Condition) != 0 {
		t.Errorf("bucket location statement must not have prefix condition: %v", locationStmt.Condition)
	}

	// Verify team prefix is included in list conditions
	listStmt := policy.Statement[1]
	if !stringSliceContains(listStmt.Action, "s3:ListBucket") {
		t.Errorf("expected list action in list statement: %v", listStmt.Action)
	}
	condition := listStmt.Condition["StringLike"].(map[string]interface{})
	prefixes := condition["s3:prefix"].([]string)
	hasAgentsParent := false
	hasTeam := false
	hasWorkerDir := false
	hasWorkerConfig := false
	hasSharedDir := false
	hasTeamsParent := false
	hasTeamDir := false
	for _, p := range prefixes {
		if p == "agents/" {
			hasAgentsParent = true
		}
		if p == "teams/team-dev" || p == "teams/team-dev/*" {
			hasTeam = true
		}
		if p == "agents/worker-1/" {
			hasWorkerDir = true
		}
		if p == "agents/worker-1/openclaw.json" {
			hasWorkerConfig = true
		}
		if p == "shared/" {
			hasSharedDir = true
		}
		if p == "teams/" {
			hasTeamsParent = true
		}
		if p == "teams/team-dev/" {
			hasTeamDir = true
		}
	}
	if !hasAgentsParent {
		t.Errorf("expected agents parent prefix in list conditions: %v", prefixes)
	}
	if !hasTeam {
		t.Errorf("expected team prefix in list conditions: %v", prefixes)
	}
	if !hasWorkerDir {
		t.Errorf("expected worker directory prefix in list conditions: %v", prefixes)
	}
	if !hasWorkerConfig {
		t.Errorf("expected worker config prefix in list conditions: %v", prefixes)
	}
	if !hasSharedDir {
		t.Errorf("expected shared directory prefix in list conditions: %v", prefixes)
	}
	if !hasTeamsParent {
		t.Errorf("expected teams parent prefix in list conditions: %v", prefixes)
	}
	if !hasTeamDir {
		t.Errorf("expected team directory prefix in list conditions: %v", prefixes)
	}
	if !stringSliceContains(prefixes, "agentteams-config/packages/*") {
		t.Errorf("expected AgentSpec package prefix in list conditions: %v", prefixes)
	}

	// Verify team resource in RW statement
	rwStmt := policy.Statement[2]
	hasTeamResource := false
	hasTeamExactResource := false
	hasWorkerDirResource := false
	hasWorkerExactResource := false
	hasSharedDirResource := false
	hasSharedExactResource := false
	hasTeamDirResource := false
	for _, r := range rwStmt.Resource {
		if r == "arn:aws:s3:::agentteams-storage/teams/team-dev/*" {
			hasTeamResource = true
		}
		if r == "arn:aws:s3:::agentteams-storage/teams/team-dev" {
			hasTeamExactResource = true
		}
		if r == "arn:aws:s3:::agentteams-storage/agents/worker-1" {
			hasWorkerExactResource = true
		}
		if r == "arn:aws:s3:::agentteams-storage/agents/worker-1/" {
			hasWorkerDirResource = true
		}
		if r == "arn:aws:s3:::agentteams-storage/shared/tasks" {
			hasSharedExactResource = true
		}
		if r == "arn:aws:s3:::agentteams-storage/shared/tasks/" {
			hasSharedDirResource = true
		}
		if r == "arn:aws:s3:::agentteams-storage/teams/team-dev/" {
			hasTeamDirResource = true
		}
	}
	if !hasTeamResource {
		t.Errorf("expected team resource in RW statement: %v", rwStmt.Resource)
	}
	if !hasTeamExactResource {
		t.Errorf("expected exact team resource in RW statement: %v", rwStmt.Resource)
	}
	if !hasWorkerExactResource {
		t.Errorf("expected exact worker resource in RW statement: %v", rwStmt.Resource)
	}
	if !hasWorkerDirResource {
		t.Errorf("expected worker directory resource in RW statement: %v", rwStmt.Resource)
	}
	if !hasSharedExactResource {
		t.Errorf("expected exact shared resource in RW statement: %v", rwStmt.Resource)
	}
	if !hasSharedDirResource {
		t.Errorf("expected shared directory resource in RW statement: %v", rwStmt.Resource)
	}
	if !hasTeamDirResource {
		t.Errorf("expected team directory resource in RW statement: %v", rwStmt.Resource)
	}
	packageResource := "arn:aws:s3:::agentteams-storage/agentteams-config/packages/*"
	if stringSliceContains(rwStmt.Resource, packageResource) {
		t.Errorf("AgentSpec packages must not be writable: %v", rwStmt.Resource)
	}

	readStmt := policy.Statement[3]
	if len(readStmt.Action) != 1 || readStmt.Action[0] != "s3:GetObject" {
		t.Errorf("AgentSpec package statement actions = %v, want GetObject only", readStmt.Action)
	}
	if !stringSliceContains(readStmt.Resource, packageResource) {
		t.Errorf("expected read-only AgentSpec package resource: %v", readStmt.Resource)
	}
}

func TestMinIOAdminClient_BuildWorkerPolicyNoTeam(t *testing.T) {
	c := NewMinIOAdminClient(Config{Bucket: "agentteams-storage"})

	policy := c.buildWorkerPolicy("worker-solo", "agentteams-storage", "", false, false)

	rwStmt := policy.Statement[2]
	for _, r := range rwStmt.Resource {
		if r == "arn:aws:s3:::agentteams-storage/teams/*" {
			t.Error("solo worker should not have team resource")
		}
		if r == "arn:aws:s3:::agentteams-storage/manager/*" {
			t.Error("non-manager worker should not have manager resource")
		}
	}
}

func TestMinIOAdminClient_BuildManagerPolicy(t *testing.T) {
	c := NewMinIOAdminClient(Config{Bucket: "agentteams-storage"})

	policy := c.buildWorkerPolicy("default", "agentteams-storage", "", true, false)

	if len(policy.Statement) != 4 {
		t.Fatalf("expected 4 statements, got %d", len(policy.Statement))
	}

	// Verify manager prefix in list conditions
	listStmt := policy.Statement[1]
	condition := listStmt.Condition["StringLike"].(map[string]interface{})
	prefixes := condition["s3:prefix"].([]string)
	hasManager := false
	hasManagerDir := false
	for _, p := range prefixes {
		if p == "manager" || p == "manager/*" {
			hasManager = true
		}
		if p == "manager/" {
			hasManagerDir = true
		}
	}
	if !hasManager {
		t.Errorf("expected manager prefix in list conditions: %v", prefixes)
	}
	if !hasManagerDir {
		t.Errorf("expected manager directory prefix in list conditions: %v", prefixes)
	}
	if !stringSliceContains(prefixes, "agents/*") {
		t.Errorf("expected Manager to list Worker agent prefixes: %v", prefixes)
	}

	// Verify manager resource in RW statement
	rwStmt := policy.Statement[2]
	hasManagerResource := false
	hasManagerDirResource := false
	for _, r := range rwStmt.Resource {
		if r == "arn:aws:s3:::agentteams-storage/manager/*" {
			hasManagerResource = true
		}
		if r == "arn:aws:s3:::agentteams-storage/manager/" {
			hasManagerDirResource = true
		}
	}
	if !hasManagerResource {
		t.Errorf("expected manager resource in RW statement: %v", rwStmt.Resource)
	}
	if !hasManagerDirResource {
		t.Errorf("expected manager directory resource in RW statement: %v", rwStmt.Resource)
	}
	if !stringSliceContains(rwStmt.Resource, "arn:aws:s3:::agentteams-storage/agents/*") {
		t.Errorf("expected Manager to manage Worker agent objects: %v", rwStmt.Resource)
	}
}

func TestMinIOAdminClient_EnsurePolicyOverwritesWithoutAccessGap(t *testing.T) {
	dir := t.TempDir()
	argsPath := filepath.Join(dir, "args")
	mcPath := filepath.Join(dir, "mc")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$MC_ARGS_FILE"
case "$*" in
  "admin policy attach "*) echo "Policy already attached to user" >&2; exit 1 ;;
esac
exit 0
`
	if err := os.WriteFile(mcPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MC_ARGS_FILE", argsPath)

	c := NewMinIOAdminClient(Config{
		MCBinary: mcPath,
		Bucket:   "agentteams-storage",
	})
	if err := c.EnsurePolicy(t.Context(), PolicyRequest{WorkerName: "worker-1"}); err != nil {
		t.Fatalf("EnsurePolicy failed: %v", err)
	}

	data, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("mc calls = %v, want create/attach", lines)
	}
	wantPrefixes := []string{
		"admin policy create agentteams worker-worker-1 ",
		"admin policy attach agentteams worker-worker-1 --user worker-1",
	}
	for i, want := range wantPrefixes {
		if !strings.HasPrefix(lines[i], want) {
			t.Fatalf("mc call %d = %q, want prefix %q", i, lines[i], want)
		}
	}
}

func TestNewMinIOClient_Defaults(t *testing.T) {
	c := NewMinIOClient(Config{})
	if c.config.MCBinary != "mc" {
		t.Errorf("MCBinary = %q, want mc", c.config.MCBinary)
	}
	if c.config.Alias != "agentteams" {
		t.Errorf("Alias = %q, want agentteams", c.config.Alias)
	}
}

func stringSliceContains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestWorkerPolicySharedNarrowing(t *testing.T) {
	c := NewMinIOAdminClient(Config{})
	allowResources := func(policy s3Policy) []string {
		var out []string
		for _, st := range policy.Statement {
			if st.Effect == "Allow" {
				out = append(out, st.Resource...)
			}
		}
		return out
	}
	plain := c.buildWorkerPolicy("worker-1", "agentteams-storage", "team-dev", false, false)
	for _, r := range allowResources(plain) {
		if r == "arn:aws:s3:::agentteams-storage/shared/*" || r == "arn:aws:s3:::agentteams-storage/shared/projects/*" || r == "arn:aws:s3:::agentteams-storage/shared/reports/*" {
			t.Errorf("non-leader policy must not grant %s (T-55 option A)", r)
		}
	}
	for _, want := range []string{"arn:aws:s3:::agentteams-storage/shared/tasks/*", "arn:aws:s3:::agentteams-storage/shared/events/*"} {
		found := false
		for _, r := range allowResources(plain) {
			if r == want {
				found = true
			}
		}
		if !found {
			t.Errorf("non-leader policy must grant %s", want)
		}
	}
	leader := c.buildWorkerPolicy("leader-1", "agentteams-storage", "team-dev", false, true)
	found := false
	for _, r := range allowResources(leader) {
		if r == "arn:aws:s3:::agentteams-storage/shared/projects/*" {
			found = true
		}
	}
	if !found {
		t.Error("leader policy must grant shared/projects/* (project reports)")
	}
}
