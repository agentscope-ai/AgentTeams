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
	if len(policy.Statement) != 6 {
		t.Fatalf("expected 6 statements, got %d", len(policy.Statement))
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
		if p == "teams/team-dev/shared/tasks/*" || p == "teams/team-dev/shared/events/*" {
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

	// Verify team subprefix resources in RW statement (T-55: no blanket
	// teams/<team>/* grant; enumerated subprefixes only).
	rwStmt := policy.Statement[2]
	hasTeamResource := false
	hasTeamExactResource := false
	hasWorkerDirResource := false
	hasWorkerExactResource := false
	hasSharedDirResource := false
	hasSharedExactResource := false
	hasTeamDirResource := false
	for _, r := range rwStmt.Resource {
		if r == "arn:aws:s3:::agentteams-storage/teams/team-dev/shared/tasks/*" {
			hasTeamResource = true
		}
		if r == "arn:aws:s3:::agentteams-storage/teams/team-dev/shared/tasks" {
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
		if r == "arn:aws:s3:::agentteams-storage/teams/team-dev/shared/tasks/" {
			hasTeamDirResource = true
		}
	}
	if !hasTeamResource {
		t.Errorf("expected team shared/tasks resource in RW statement: %v", rwStmt.Resource)
	}
	if !hasTeamExactResource {
		t.Errorf("expected exact team shared/tasks resource in RW statement: %v", rwStmt.Resource)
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

	sharedReadStmt := policy.Statement[3]
	if len(sharedReadStmt.Action) != 1 || sharedReadStmt.Action[0] != "s3:GetObject" {
		t.Errorf("shared read statement actions = %v, want GetObject only", sharedReadStmt.Action)
	}
	for _, want := range []string{
		"arn:aws:s3:::agentteams-storage/shared/reports/*",
		"arn:aws:s3:::agentteams-storage/shared/knowledge/*",
	} {
		if !stringSliceContains(sharedReadStmt.Resource, want) {
			t.Errorf("expected read-only shared resource %s: %v", want, sharedReadStmt.Resource)
		}
	}

	readStmt := policy.Statement[4]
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

	if len(policy.Statement) != 5 {
		t.Fatalf("expected 5 statements, got %d", len(policy.Statement))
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
	if !stringSliceContains(prefixes, "shared/*") {
		t.Errorf("expected Manager to keep listing shared/* (design 13 §3): %v", prefixes)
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
	for _, want := range []string{
		"arn:aws:s3:::agentteams-storage/shared",
		"arn:aws:s3:::agentteams-storage/shared/",
		"arn:aws:s3:::agentteams-storage/shared/*",
	} {
		if !stringSliceContains(rwStmt.Resource, want) {
			t.Errorf("Manager must keep the pre-T-55 shared/* write surface, missing %s: %v", want, rwStmt.Resource)
		}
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
	anyAllow := func(policy s3Policy, action, resource string) bool {
		for _, st := range policy.Statement {
			if st.Effect == "Allow" && stringSliceContains(st.Action, action) && stringSliceContains(st.Resource, resource) {
				return true
			}
		}
		return false
	}

	plain := c.buildWorkerPolicy("worker-1", "agentteams-storage", "team-dev", false, false)
	for _, action := range []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"} {
		for _, resource := range []string{
			"arn:aws:s3:::agentteams-storage/shared/projects/*",
			"arn:aws:s3:::agentteams-storage/shared/projects/",
		} {
			if anyAllow(plain, action, resource) {
				t.Errorf("non-leader policy must not grant %s on %s (T-55 option A: project bytes are Leader-only)", action, resource)
			}
		}
	}
	for _, action := range []string{"s3:PutObject", "s3:DeleteObject"} {
		if anyAllow(plain, action, "arn:aws:s3:::agentteams-storage/shared/reports/*") {
			t.Errorf("non-leader policy must not write shared/reports/* (%s)", action)
		}
	}
	// Long-message reports and team knowledge stay readable (read-only).
	for _, want := range []string{
		"arn:aws:s3:::agentteams-storage/shared/reports/*",
		"arn:aws:s3:::agentteams-storage/shared/knowledge/*",
	} {
		if !anyAllow(plain, "s3:GetObject", want) {
			t.Errorf("non-leader policy must read %s", want)
		}
	}
	for _, want := range []string{
		"arn:aws:s3:::agentteams-storage/shared/tasks/*",
		"arn:aws:s3:::agentteams-storage/shared/events/*",
	} {
		for _, action := range []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"} {
			if !anyAllow(plain, action, want) {
				t.Errorf("non-leader policy must grant %s on %s", action, want)
			}
		}
	}

	leader := c.buildWorkerPolicy("leader-1", "agentteams-storage", "team-dev", false, true)
	for _, action := range []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"} {
		if !anyAllow(leader, action, "arn:aws:s3:::agentteams-storage/shared/projects/*") {
			t.Errorf("leader policy must grant %s on shared/projects/* (project reports)", action)
		}
	}

	// Manager keeps the pre-T-55 shared/* write surface (design 13 §3).
	manager := c.buildWorkerPolicy("default", "agentteams-storage", "", true, false)
	for _, action := range []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"} {
		if !anyAllow(manager, action, "arn:aws:s3:::agentteams-storage/shared/*") {
			t.Errorf("manager policy must grant %s on shared/*", action)
		}
	}
}

// TestWorkerPolicyTeamNarrowing pins the 2026-12-27 T-55 narrowing of the
// blanket teams/<team>/* RW grant to enumerated subprefixes.
func TestWorkerPolicyTeamNarrowing(t *testing.T) {
	c := NewMinIOAdminClient(Config{})
	anyAllow := func(policy s3Policy, action, resource string) bool {
		for _, st := range policy.Statement {
			if st.Effect == "Allow" && stringSliceContains(st.Action, action) && stringSliceContains(st.Resource, resource) {
				return true
			}
		}
		return false
	}
	anyDeny := func(policy s3Policy, action, resource string) bool {
		for _, st := range policy.Statement {
			if st.Effect == "Deny" && stringSliceContains(st.Action, action) && stringSliceContains(st.Resource, resource) {
				return true
			}
		}
		return false
	}
	base := "arn:aws:s3:::agentteams-storage/teams/team-dev"
	policy := c.buildWorkerPolicy("worker-1", "agentteams-storage", "team-dev", false, false)

	// No blanket team grant, in any form, for any action.
	for _, r := range []string{base, base + "/", base + "/*"} {
		for _, action := range []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:ListBucket"} {
			if anyAllow(policy, action, r) {
				t.Errorf("team policy must not grant %s on blanket %s", action, r)
			}
		}
	}
	// Writable: own task artifacts, event archive, own memory-digest only.
	for _, r := range []string{base + "/shared/tasks/*", base + "/shared/events/*", base + "/memory-digest/worker-1/*"} {
		for _, action := range []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"} {
			if !anyAllow(policy, action, r) {
				t.Errorf("team policy must grant %s on %s", action, r)
			}
		}
	}
	// Read-only: skills, facts, reports, knowledge, others' digest, legacy projects.
	for _, r := range []string{
		base + "/skills/*", base + "/facts/*", base + "/shared/reports/*",
		base + "/shared/knowledge/*", base + "/memory-digest/*", base + "/shared/projects/*",
	} {
		if !anyAllow(policy, "s3:GetObject", r) {
			t.Errorf("team policy must read %s", r)
		}
		for _, action := range []string{"s3:PutObject", "s3:DeleteObject"} {
			if anyAllow(policy, action, r) {
				t.Errorf("team policy must not grant %s on read-only %s", action, r)
			}
		}
	}
	// Team shared root is readable (mc mirror of teams/<team>/shared/)
	// but never writable (T-33 FAIL-2).
	for _, r := range []string{base + "/shared", base + "/shared/", base + "/shared/*"} {
		if !anyAllow(policy, "s3:GetObject", r) {
			t.Errorf("team policy must read %s", r)
		}
		for _, action := range []string{"s3:PutObject", "s3:DeleteObject"} {
			if anyAllow(policy, action, r) {
				t.Errorf("team policy must not grant %s on %s", action, r)
			}
		}
	}
	if !anyAllow(policy, "s3:ListBucket", "arn:aws:s3:::agentteams-storage") {
		t.Errorf("team policy must keep ListBucket on the bucket")
	}
	// Another member's digest contribution is not writable.
	if anyAllow(policy, "s3:PutObject", base+"/memory-digest/other/*") {
		t.Errorf("worker must not write another member's memory-digest contribution")
	}
	// Legacy team project bytes: writes explicitly denied, reads kept.
	for _, action := range []string{"s3:PutObject", "s3:DeleteObject"} {
		if !anyDeny(policy, action, "arn:aws:s3:::agentteams-storage/teams/*/shared/projects/*") {
			t.Errorf("non-manager policy must deny %s on teams/*/shared/projects/*", action)
		}
	}
	// Manager keeps its pre-T-55 surface: no legacy-projects deny.
	manager := c.buildWorkerPolicy("default", "agentteams-storage", "", true, false)
	if anyDeny(manager, "s3:PutObject", "arn:aws:s3:::agentteams-storage/teams/*/shared/projects/*") {
		t.Errorf("manager policy must keep the pre-T-55 shared/* surface (no legacy projects deny)")
	}
	// Solo worker (no team) gets no team subprefix grants at all.
	solo := c.buildWorkerPolicy("solo", "agentteams-storage", "", false, false)
	if anyAllow(solo, "s3:GetObject", "arn:aws:s3:::agentteams-storage/teams/team-dev/shared/tasks/*") {
		t.Errorf("solo worker must not get team subprefix grants")
	}
}

// TestWorkerPolicyProjectsUID pins enumerated-only projects/<uid>/ grants.
func TestWorkerPolicyProjectsUID(t *testing.T) {
	c := NewMinIOAdminClient(Config{})
	anyAllow := func(policy s3Policy, action, resource string) bool {
		for _, st := range policy.Statement {
			if st.Effect == "Allow" && stringSliceContains(st.Action, action) && stringSliceContains(st.Resource, resource) {
				return true
			}
		}
		return false
	}
	// No uid enumerated: no projects/ grant of any form.
	plain := c.buildWorkerPolicy("worker-1", "agentteams-storage", "team-dev", false, false)
	for _, r := range []string{
		"arn:aws:s3:::agentteams-storage/projects",
		"arn:aws:s3:::agentteams-storage/projects/",
		"arn:aws:s3:::agentteams-storage/projects/*",
	} {
		for _, action := range []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"} {
			if anyAllow(plain, action, r) {
				t.Errorf("policy without enumerated uids must not grant %s on %s", action, r)
			}
		}
	}
	// Enumerated uid: RW on exactly that prefix (duplicates collapse).
	withUID := c.buildWorkerPolicy("worker-1", "agentteams-storage", "team-dev", false, false, "proj-01ARZ", "proj-01ARZ")
	count := 0
	for _, st := range withUID.Statement {
		for _, r := range st.Resource {
			if r == "arn:aws:s3:::agentteams-storage/projects/proj-01ARZ/*" {
				count++
			}
		}
	}
	if count != 1 {
		t.Errorf("enumerated uid resource granted %d times, want 1 (dedupe)", count)
	}
	for _, action := range []string{"s3:GetObject", "s3:PutObject", "s3:DeleteObject"} {
		if !anyAllow(withUID, action, "arn:aws:s3:::agentteams-storage/projects/proj-01ARZ/*") {
			t.Errorf("enumerated uid must grant %s on projects/proj-01ARZ/*", action)
		}
	}
	if anyAllow(withUID, "s3:PutObject", "arn:aws:s3:::agentteams-storage/projects/other-uid/*") {
		t.Errorf("non-enumerated project uid must not be writable")
	}
	// Invalid uids are dropped by buildWorkerPolicy and rejected by EnsurePolicy.
	bad := c.buildWorkerPolicy("worker-1", "agentteams-storage", "", false, false, "../escape", "a/b", "*")
	if anyAllow(bad, "s3:PutObject", "arn:aws:s3:::agentteams-storage/projects/*") {
		t.Errorf("invalid uids must not widen the projects/ grant")
	}
	if err := c.EnsurePolicy(t.Context(), PolicyRequest{WorkerName: "worker-1", ProjectUIDs: []string{"../escape"}}); err == nil {
		t.Errorf("EnsurePolicy must reject invalid project uid")
	}
}
