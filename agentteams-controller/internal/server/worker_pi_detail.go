// Package server — Pi extension detail read surface (controller-side).
//
// Pi workers have no management surface of their own that a
// deployment-level view can query: the .pi agent state directory (the
// extensions, the gateway-native model config, and the credential
// store) is written by the pi harness runtime inside the worker
// container, and the deployment-level views (worker CR, skill catalog,
// package stack view) cannot see it. The workbench therefore has no way
// to answer "which extensions does this Pi worker actually load, which
// MCP servers do they mount, and which model provider config does it
// use".
//
// The controller closes that gap with ONE read-only container exec
// (embedded docker mode holds the docker socket — the same exec
// capability the DSH plugin surface uses): a fixed sh -c script that
// cats/ls's the .pi state and reports it back marker-delimited. The
// handler then performs STATIC text extraction controller-side (the
// extension JS is never executed, inside the container or out):
// extension manifests, registerMcpServer declarations, and model
// provider entries.
//
// Redaction guarantees (the response is a public read surface):
//
//   - .pi/auth.json is NEVER read: its existence is reported with a
//     test -f inside the container, and its content never leaves the
//     container at all.
//   - MCP server env values are never extracted: only the env KEY
//     NAMES are reported (the values may be literal secrets or
//     references to secret-bearing variables).
//   - .pi/models.json credential fields (apiKey/token/secret/
//     password/...) are never returned: only their key names are
//     reported, and a top-level "redacted" list names every masked
//     location for UI honesty.
//
// Route (fixed; embedded mode only — the exec capability is
// docker-backend only, so kube-mode deployments answer a uniform 503
// that cannot be used to probe worker existence):
//
//	GET  /api/v1/workers/{name}/pi-detail
//
// Discipline mirrors the worker DSH-plugin surface
// (worker_dsh_plugins.go): embedded-mode gate, worker CR resolution
// (404, never 403 — worker existence cannot be probed), team scope via
// the findTeamMember predicate, one synchronous exec with a fixed
// timeout. A stale CR without a running container surfaces as an exec
// error and answers 502 (docker exec requires a running container).
//
// Runtime gate (inverted against the DSH plugin surface, aligned with
// the worker package surface): only pi workers expose this surface —
// any other runtime answers 400 BEFORE any container access.
//
// The surface is read-only: it never mutates the worker container, so
// no audit logging is required (consistent with the GET inventory
// surfaces).
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// piDetailExecTimeout bounds the single synchronous read-only exec
	// (one sh -c that cats/ls's the agent's .pi state — far under the
	// bound in practice).
	piDetailExecTimeout = 30 * time.Second

	// piDetailFileCap caps each file's contribution to the exec readout
	// (bounded output: a misbehaving agent directory cannot bloat the
	// readout). package.json and models.json stay far below it; the JS
	// entry files are the ones that can grow.
	piDetailFileCap = 64 << 10
)

// piTemplateExtDir is the baked template extension directory inside the
// pi worker image (the source="template" entries of the view).
const piTemplateExtDir = "/opt/agentteams/pi-template/extensions"

var (
	// piMcpServerCallPattern finds registerMcpServer(...) call sites in
	// extension JS. The extraction is static text matching — the JS is
	// never executed.
	piMcpServerCallPattern = regexp.MustCompile(`\bregisterMcpServer\s*\(`)
	// piToolCallPattern finds registerTool(...) call sites (best
	// effort; the tool declaration surfaces the bare tool name).
	piToolCallPattern = regexp.MustCompile(`\bregisterTool\s*\(`)
	// piSensitiveKeyPattern matches JSON object keys whose values are
	// credentials. Such values are never returned; only the key names
	// are reported (existence + key names only).
	piSensitiveKeyPattern = regexp.MustCompile(`(?i)(api[_-]?key|access[_-]?key|secret|token|password|passwd|credential|bearer)`)
)

// piDetailExecer is the minimal backend capability this handler needs
// (the Docker backend implements it in embedded mode; the kubernetes
// backend does not expose container exec, which is why the surface is
// embedded-gated).
type piDetailExecer interface {
	Exec(ctx context.Context, name string, command []string, timeout time.Duration) (string, string, int, error)
}

// piDetailHandler serves the read-only Pi extension detail view on pi
// workers.
type piDetailHandler struct {
	client    client.Client
	namespace string
	kubeMode  string

	// execBackend resolves the worker's exec-capable backend. Injectable
	// for tests; the default reads from the backend registry.
	execBackend func(ctx context.Context, name string) (piDetailExecer, error)
}

// NewPiDetailHandler creates the handler with the default backend
// resolution from the registry (the auto-detected worker backend — docker
// in embedded mode — matching how the dsh-plugin handler resolves its
// backend).
func NewPiDetailHandler(c client.Client, namespace, kubeMode string, reg *backend.Registry) *piDetailHandler {
	h := &piDetailHandler{client: c, namespace: namespace, kubeMode: kubeMode}
	h.execBackend = func(ctx context.Context, _ string) (piDetailExecer, error) {
		if reg == nil {
			return nil, fmt.Errorf("no worker backend available")
		}
		b := reg.DetectWorkerBackend(ctx)
		if b == nil {
			return nil, fmt.Errorf("no worker backend available")
		}
		eb, ok := b.(piDetailExecer)
		if !ok {
			return nil, fmt.Errorf("worker backend %q does not support container exec", b.Name())
		}
		return eb, nil
	}
	return h
}

// piDetailScope validates the worker name, enforces embedded mode and the
// pi runtime gate plus team scope, and resolves the exec-capable backend.
// Mirrors the dsh-plugin and worker-packages pipelines.
func (h *piDetailHandler) piDetailScope(w http.ResponseWriter, r *http.Request, name string) (piDetailExecer, *v1beta1.Worker, bool) {
	if name == "" || !workerNamePattern.MatchString(name) {
		httputil.WriteError(w, http.StatusBadRequest, "worker name is required and must be a valid DNS label")
		return nil, nil, false
	}
	// Uniform 503 in non-embedded mode: the exec capability is
	// docker-backend only, and a uniform answer keeps worker existence
	// unprobed — same discipline as the dsh-plugin surface.
	if h.kubeMode != "embedded" {
		httputil.WriteError(w, http.StatusServiceUnavailable, "pi detail requires embedded mode")
		return nil, nil, false
	}
	var worker v1beta1.Worker
	if err := h.client.Get(r.Context(), client.ObjectKey{Name: name, Namespace: h.namespace}, &worker); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return nil, nil, false
		}
		writeK8sError(w, "get worker pi-detail", err)
		return nil, nil, false
	}
	// Runtime gate: the .pi agent state directory exists only on pi
	// workers; anything else is 400 before any container access
	// (inverted against the DSH plugin surface, aligned with the worker
	// package surface).
	if rt := worker.Spec.Runtime; rt != backend.RuntimePI {
		httputil.WriteError(w, http.StatusBadRequest, "pi detail is only supported for pi workers")
		return nil, nil, false
	}
	// Team scope: same boundary as the dsh-plugin surface (standalone
	// workers hide from team-scoped callers as 404; L3 humans may read
	// exactly their assigned workers).
	teamObj, _, _, err := findTeamMember(r.Context(), h.client, h.namespace, name)
	if err != nil {
		writeK8sError(w, "get worker pi-detail", err)
		return nil, nil, false
	}
	teamName := ""
	if teamObj != nil {
		teamName = teamObj.Name
	}
	if caller := authpkg.CallerFromContext(r.Context()); caller != nil &&
		(caller.Role == authpkg.RoleTeamLeader || caller.Role == authpkg.RoleHuman) {
		allowed := caller.TeamMatches(teamName)
		if !allowed && r.Method == http.MethodGet {
			allowed = caller.WorkerReadable(teamName, name)
		}
		if !allowed {
			httputil.WriteError(w, http.StatusNotFound, "worker not found")
			return nil, nil, false
		}
	}
	eb, err := h.execBackend(r.Context(), name)
	if err != nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "worker exec backend unavailable: "+err.Error())
		return nil, nil, false
	}
	return eb, &worker, true
}

// List serves GET /api/v1/workers/{name}/pi-detail: the pi worker's
// extension inventory plus model provider config, read from the worker
// container with ONE read-only exec (no mutation, no audit log —
// consistent with the GET inventory surfaces).
func (h *piDetailHandler) List(w http.ResponseWriter, r *http.Request) {
	eb, _, ok := h.piDetailScope(w, r, r.PathValue("name"))
	if !ok {
		return
	}
	name := r.PathValue("name")
	cmd := []string{"sh", "-c", piDetailReadoutScript()}
	out, _, exit, err := eb.Exec(r.Context(), name, cmd, piDetailExecTimeout)
	if err != nil {
		// A stale CR without a running container surfaces here as an
		// exec error (docker exec requires a running container): 502,
		// same discipline as the dsh-plugin inventory read.
		httputil.WriteError(w, http.StatusBadGateway, "worker exec failed: "+err.Error())
		return
	}
	if exit != 0 {
		// The readout script always ends with "exit 0"; a non-zero exit
		// means the container shell itself failed — report 502 rather
		// than guessing an empty view.
		httputil.WriteError(w, http.StatusBadGateway, fmt.Sprintf("worker exec failed (exit %d)", exit))
		return
	}
	writePiDetailJSON(w, http.StatusOK, parsePiDetailReadout(name, out))
}

// piDetailReadoutScript builds the single read-only sh -c readout. It
// cats/ls's only — it never writes anything, never executes JS, and
// bounds every file with head -c (piDetailFileCap) so a misbehaving agent
// directory cannot bloat the readout. The .pi/auth.json content is NEVER
// cat'ed: its existence is reported with test -f (the content is a
// credential store and must not leave the container).
//
// Marker protocol (line-oriented, prefix-matched on the Go side): a line
// that equals/starts with ===AGENTDIR===, ===EXT===, ===EXTPKG===,
// ===EXTFILE===, ===MODELS===, ===AUTH===, or ===SKILLS=== opens a
// section; every other line is content of the current section (an
// unknown marker-looking line inside file content is kept as content).
func piDetailReadoutScript() string {
	fileCap := strconv.Itoa(piDetailFileCap)
	return `W=${AGENTTEAMS_WORKER_NAME:-}; A="${AGENTTEAMS_WORKER_HOME:-/root/agentteams-fs/agents/$W}/.pi"; ` +
		`echo ===AGENTDIR===; printf '%s\n' "$A"; ` +
		`for d in "$A"/extensions/*/; do [ -d "$d" ] || continue; ` +
		`echo "===EXT===agent|$(basename "$d")"; echo ===EXTPKG===; head -c ` + fileCap + ` "$d/package.json" 2>/dev/null; echo; ` +
		`for f in "$d"*.js; do [ -f "$f" ] || continue; echo "===EXTFILE===$(basename "$f")"; head -c ` + fileCap + ` "$f"; echo; done; done; ` +
		`for d in ` + piTemplateExtDir + `/*/; do [ -d "$d" ] || continue; ` +
		`echo "===EXT===template|$(basename "$d")"; echo ===EXTPKG===; head -c ` + fileCap + ` "$d/package.json" 2>/dev/null; echo; ` +
		`for f in "$d"*.js; do [ -f "$f" ] || continue; echo "===EXTFILE===$(basename "$f")"; head -c ` + fileCap + ` "$f"; echo; done; done; ` +
		`echo ===MODELS===; head -c ` + fileCap + ` "$A/models.json" 2>/dev/null; echo; ` +
		`echo ===AUTH===; if [ -f "$A/auth.json" ]; then echo present; else echo absent; fi; ` +
		`echo ===SKILLS===; [ -d "$A/skills" ] && ls "$A/skills" 2>/dev/null; exit 0`
}

// piExtRecord is one extension directory as read from the container
// (source "agent" = the worker's own .pi/extensions, "template" = the
// baked image template).
type piExtRecord struct {
	source string
	dir    string
	pkgRaw string
	files  map[string]string // entry file basename -> bounded content
}

// parsePiDetailReadout splits the marker-delimited exec readout and
// builds the pi detail view: extensions with static MCP-server / tool
// extraction, model provider entries with redacted credential fields,
// auth presence, and skill names.
func parsePiDetailReadout(workerName, out string) map[string]interface{} {
	agentDir := ""
	var exts []*piExtRecord
	var cur *piExtRecord
	section := "" // "", "agentdir", "extpkg", "extfile", "models", "auth", "skills"
	curFile := ""
	modelsRaw := ""
	authState := ""
	var skillNames []string
	var warnings []string
	redacted := []string{}

	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case line == "===AGENTDIR===":
			section = "agentdir"
		case strings.HasPrefix(line, "===EXT==="):
			src, dirName, ok := strings.Cut(strings.TrimPrefix(line, "===EXT==="), "|")
			if ok {
				cur = &piExtRecord{source: src, dir: dirName, files: map[string]string{}}
				exts = append(exts, cur)
			}
			section = ""
		case line == "===EXTPKG===":
			if cur != nil {
				section = "extpkg"
			}
		case strings.HasPrefix(line, "===EXTFILE==="):
			if cur != nil {
				curFile = strings.TrimPrefix(line, "===EXTFILE===")
				section = "extfile"
			}
		case line == "===MODELS===":
			section = "models"
		case line == "===AUTH===":
			section = "auth"
		case line == "===SKILLS===":
			section = "skills"
		default:
			switch section {
			case "agentdir":
				if agentDir == "" && strings.TrimSpace(line) != "" {
					agentDir = strings.TrimSpace(line)
					section = ""
				}
			case "extpkg":
				cur.pkgRaw += line + "\n"
			case "extfile":
				cur.files[curFile] += line + "\n"
			case "models":
				modelsRaw += line + "\n"
			case "auth":
				if authState == "" && strings.TrimSpace(line) != "" {
					authState = strings.TrimSpace(line)
					section = ""
				}
			case "skills":
				if s := strings.TrimSpace(line); s != "" {
					skillNames = append(skillNames, s)
				}
			}
		}
	}

	extensionsView := []interface{}{}
	for _, rec := range exts {
		redactedFields := []string{}
		name, version, description := rec.dir, "", ""
		entries := []string{}
		if pkgRaw := strings.TrimSpace(rec.pkgRaw); pkgRaw != "" {
			var pkg struct {
				Name        string `json:"name"`
				Version     string `json:"version"`
				Description string `json:"description"`
				Pi          struct {
					Extensions []string `json:"extensions"`
				} `json:"pi"`
			}
			if err := json.Unmarshal([]byte(pkgRaw), &pkg); err != nil {
				warnings = append(warnings, "extensions/"+rec.dir+": package.json is not valid JSON")
			} else {
				if pkg.Name != "" {
					name = pkg.Name
				}
				version = pkg.Version
				description = pkg.Description
				entries = pkg.Pi.Extensions
			}
		}
		if entries == nil {
			entries = []string{}
		}
		fileNames := make([]string, 0, len(rec.files))
		for fn := range rec.files {
			fileNames = append(fileNames, fn)
		}
		sort.Strings(fileNames)
		srcs := make([]string, 0, len(fileNames))
		for _, fn := range fileNames {
			srcs = append(srcs, rec.files[fn])
		}
		mcpServers, envKeys := extractPiMcpServers(srcs)
		serversView := make([]interface{}, 0, len(mcpServers))
		for _, s := range mcpServers {
			serversView = append(serversView, map[string]interface{}{
				"name": s.name, "type": s.typ, "command": s.command,
				"args": s.args, "env_keys": s.envKeys,
			})
		}
		tools := extractPiToolNames(srcs)
		for _, k := range dedupeSorted(envKeys) {
			redactedFields = append(redactedFields, "env."+k)
			redacted = append(redacted, "extensions/"+rec.dir+":env."+k)
		}
		extensionsView = append(extensionsView, map[string]interface{}{
			"name":            name,
			"version":         version,
			"description":     description,
			"source":          rec.source,
			"dir":             rec.dir,
			"entries":         entries,
			"mcp_servers":     serversView,
			"tools":           tools,
			"redacted_fields": redactedFields,
		})
	}

	modelEntries, modelRedacted := extractPiModels(modelsRaw, &warnings)
	for _, k := range modelRedacted {
		redacted = append(redacted, "models.json:"+k)
	}
	if authState == "present" {
		// Honest bookkeeping: the credential file exists and its content
		// is never read — name it so the UI can explain the omission.
		redacted = append(redacted, "auth.json:content")
	}

	if warnings == nil {
		warnings = []string{}
	}
	return map[string]interface{}{
		"worker":       workerName,
		"runtime":      "pi",
		"agent_dir":    agentDir,
		"extensions":   extensionsView,
		"models":       modelEntries,
		"auth_present": authState == "present",
		"skills":       dedupeSorted(skillNames),
		"redacted":     dedupeSorted(redacted),
		"warnings":     warnings,
	}
}

// piMcpServer is one statically extracted registerMcpServer declaration.
type piMcpServer struct {
	name    string
	typ     string
	command string
	args    []string
	envKeys []string
}

// extractPiMcpServers performs a STATIC extraction of registerMcpServer
// declarations from extension JS text. It never executes the text: the
// extraction is a string/brace-aware scan over the source. Env VALUES
// are discarded at the extraction point — only the env key names are
// reported (the values may be literal secrets or references to
// secret-bearing variables).
func extractPiMcpServers(srcs []string) ([]piMcpServer, []string) {
	servers := []piMcpServer{}
	envKeys := []string{}
	for _, src := range srcs {
		for _, m := range piMcpServerCallPattern.FindAllStringIndex(src, -1) {
			name, after, ok := readPiCallNameArg(src, m[1])
			if !ok || name == "" {
				continue
			}
			srv := piMcpServer{name: name, args: []string{}, envKeys: []string{}}
			// The options object is the first '{' after the name argument,
			// with only a comma and whitespace in between (so a later
			// function body never gets mistaken for the options object).
			tail := src[after:]
			k := 0
			for k < len(tail) && isPiSpace(tail[k]) {
				k++
			}
			if k < len(tail) && tail[k] == ',' {
				k++
				for k < len(tail) && isPiSpace(tail[k]) {
					k++
				}
			}
			if k < len(tail) && tail[k] == '{' {
				objText := jsBalancedObject(src, after+k)
				if objText != "" {
					srv.typ = piJSStringProp(objText, "type")
					srv.command = piJSStringProp(objText, "command")
					srv.args = piJSStringArrayProp(objText, "args")
					if envText := piJSObjectProp(objText, "env"); envText != "" {
						srv.envKeys = jsObjectTopLevelKeys(envText)
						envKeys = append(envKeys, srv.envKeys...)
					}
				}
			}
			if srv.args == nil {
				srv.args = []string{}
			}
			servers = append(servers, srv)
		}
	}
	return servers, envKeys
}

// extractPiToolNames performs a best-effort static extraction of
// registerTool(...) tool names from extension JS text (the Pi extension
// API's tool declaration surfaces the bare tool name). It never executes
// the text.
func extractPiToolNames(srcs []string) []string {
	tools := []string{}
	seen := map[string]bool{}
	for _, src := range srcs {
		for _, m := range piToolCallPattern.FindAllStringIndex(src, -1) {
			name, _, ok := readPiCallNameArg(src, m[1])
			if ok && name != "" && !seen[name] {
				seen[name] = true
				tools = append(tools, name)
			}
		}
	}
	sort.Strings(tools)
	return tools
}

// readPiCallNameArg reads the first argument of a call whose opening
// paren ends at pos (just past the "("): a single/double-quoted string
// literal or a bare identifier. It returns the value, the index just
// after the argument, and whether it was read.
func readPiCallNameArg(src string, pos int) (string, int, bool) {
	i := pos
	for i < len(src) && isPiSpace(src[i]) {
		i++
	}
	if i >= len(src) {
		return "", 0, false
	}
	c := src[i]
	if c == '"' || c == '\'' {
		j := i + 1
		for j < len(src) {
			if src[j] == '\\' {
				j += 2
				continue
			}
			if src[j] == c {
				return src[i+1 : j], j + 1, true
			}
			j++
		}
		return "", 0, false
	}
	if isPiIdentStart(c) {
		j := i
		for j < len(src) && isPiIdentChar(src[j]) {
			j++
		}
		return src[i:j], j, true
	}
	return "", 0, false
}

func isPiSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isPiIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isPiIdentChar(c byte) bool {
	return isPiIdentStart(c) || (c >= '0' && c <= '9')
}

// jsBalancedObject returns the substring of text that is the object
// literal beginning at startIdx (the index of the opening brace). It
// tracks string/template literals and line/block comments so braces
// inside them never count. It returns "" when the literal is
// unbalanced (a truncated file).
func jsBalancedObject(text string, startIdx int) string {
	depth := 0
	inStr := byte(0)
	escaped := false
	lineComment := false
	blockComment := false
	for i := startIdx; i < len(text); i++ {
		c := text[i]
		if lineComment {
			if c == '\n' {
				lineComment = false
			}
			continue
		}
		if blockComment {
			if c == '*' && i+1 < len(text) && text[i+1] == '/' {
				blockComment = false
				i++
			}
			continue
		}
		if inStr != 0 {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == inStr {
				inStr = 0
			}
			continue
		}
		switch {
		case c == '/' && i+1 < len(text) && text[i+1] == '/':
			lineComment = true
			i++
		case c == '/' && i+1 < len(text) && text[i+1] == '*':
			blockComment = true
			i++
		case c == '"' || c == '\'' || c == '`':
			inStr = c
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return text[startIdx : i+1]
			}
		}
	}
	return ""
}

// jsObjectTopLevelKeys scans an object literal's text (including its
// outer braces) and returns its top-level property keys in order of
// appearance. It tracks string/template state and comments so colons
// inside string values or comments never count as key separators, and
// skips nested containers by depth.
func jsObjectTopLevelKeys(text string) []string {
	keys := []string{}
	depth := 0
	inStr := byte(0)
	escaped := false
	lineComment := false
	blockComment := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if lineComment {
			if c == '\n' {
				lineComment = false
			}
			continue
		}
		if blockComment {
			if c == '*' && i+1 < len(text) && text[i+1] == '/' {
				blockComment = false
				i++
			}
			continue
		}
		if inStr != 0 {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == inStr {
				inStr = 0
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			inStr = c
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case ':':
			if depth == 1 {
				if key := piTokenBeforeColon(text[:i]); key != "" {
					keys = append(keys, key)
				}
			}
		case '/':
			if i+1 < len(text) && text[i+1] == '/' {
				lineComment = true
				i++
			} else if i+1 < len(text) && text[i+1] == '*' {
				blockComment = true
				i++
			}
		}
	}
	return keys
}

// piTokenBeforeColon returns the property key token that immediately
// precedes the colon at the end of prefix: a quoted string or a bare
// identifier.
func piTokenBeforeColon(prefix string) string {
	j := len(prefix)
	for j > 0 && isPiSpace(prefix[j-1]) {
		j--
	}
	if j == 0 {
		return ""
	}
	c := prefix[j-1]
	if c == '"' || c == '\'' {
		k := j - 2
		for k >= 0 && prefix[k] != c {
			k--
		}
		if k < 0 {
			return ""
		}
		return prefix[k+1 : j-1]
	}
	if isPiIdentChar(c) {
		k := j - 1
		for k >= 0 && isPiIdentChar(prefix[k]) {
			k--
		}
		return prefix[k+1 : j]
	}
	return ""
}

// piJSStringProp returns the string value of a top-level property named
// prop inside an object literal's text, or "" when absent (the regex is
// compiled per call — the prop set is small and fixed).
func piJSStringProp(objText, prop string) string {
	re := regexp.MustCompile(`["']?` + regexp.QuoteMeta(prop) + `["']?\s*:\s*["']([^"']*)["']`)
	if m := re.FindStringSubmatch(objText); m != nil {
		return m[1]
	}
	return ""
}

// piJSStringArrayProp returns the string elements of a top-level array
// property named prop inside an object literal's text (best effort:
// single-line arrays of string literals).
func piJSStringArrayProp(objText, prop string) []string {
	re := regexp.MustCompile(`["']?` + regexp.QuoteMeta(prop) + `["']?\s*:\s*\[([^\[\]]*)\]`)
	m := re.FindStringSubmatch(objText)
	if m == nil {
		return []string{}
	}
	litRe := regexp.MustCompile(`["']([^"']*)["']`)
	args := []string{}
	for _, lm := range litRe.FindAllStringSubmatch(m[1], -1) {
		args = append(args, lm[1])
	}
	return args
}

// piJSObjectProp returns the text (including braces) of the object value
// of a top-level property named prop inside objText, or "" when absent.
func piJSObjectProp(objText, prop string) string {
	re := regexp.MustCompile(`["']?` + regexp.QuoteMeta(prop) + `["']?\s*:\s*\{`)
	m := re.FindStringIndex(objText)
	if m == nil {
		return ""
	}
	return jsBalancedObject(objText, m[1]-1)
}

// extractPiModels projects the .pi/models.json readout into
// provider/model entries. The on-disk shape is owned by the pi harness
// runtime, so the projection is defensive: it recognizes the common
// shapes (a "providers" object, a top-level provider/model pair, or an
// array of provider entries) and reports nothing when none match (a
// warning is recorded). Sensitive fields are never returned — only
// their key names are (existence + key names only).
func extractPiModels(raw string, warnings *[]string) ([]interface{}, []string) {
	entries := []interface{}{}
	if strings.TrimSpace(raw) == "" {
		return entries, nil
	}
	var doc interface{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &doc); err != nil {
		*warnings = append(*warnings, "models.json is not valid JSON; provider/model entries are not reported")
		return entries, nil
	}
	redacted := dedupeSorted(collectPiSensitiveKeys(doc))
	switch d := doc.(type) {
	case map[string]interface{}:
		if providers, ok := d["providers"].(map[string]interface{}); ok {
			names := make([]string, 0, len(providers))
			for n := range providers {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				// Only object-valued keys are provider entries; a
				// non-object value (e.g. a "selected" marker) is
				// metadata, not a provider.
				m, ok := providers[n].(map[string]interface{})
				if !ok {
					continue
				}
				provider := n
				if pk, ok := m["provider"].(string); ok && pk != "" {
					provider = pk
				}
				model := piFirstModelName(m)
				entries = append(entries, map[string]interface{}{
					"provider":        provider,
					"model":           model,
					"redacted_fields": dedupeSorted(collectPiSensitiveKeys(providers[n])),
				})
			}
		} else if provider, ok := d["provider"].(string); ok && provider != "" {
			model, _ := d["model"].(string)
			entries = append(entries, map[string]interface{}{
				"provider":        provider,
				"model":           model,
				"redacted_fields": dedupeSorted(collectPiSensitiveKeys(d)),
			})
		}
	case []interface{}:
		for _, item := range d {
			m, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			provider, _ := m["provider"].(string)
			model, _ := m["model"].(string)
			if provider == "" && model == "" {
				continue
			}
			entries = append(entries, map[string]interface{}{
				"provider":        provider,
				"model":           model,
				"redacted_fields": dedupeSorted(collectPiSensitiveKeys(m)),
			})
		}
	}
	if len(entries) == 0 {
		*warnings = append(*warnings, "models.json carries no recognizable provider/model entries")
	}
	return entries, redacted
}

// piFirstModelName picks the first model identifier out of a provider
// config object (a "model" string, or the first entry of a "models"
// array of strings / {id} / {model} objects).
func piFirstModelName(m map[string]interface{}) string {
	if v, ok := m["model"].(string); ok {
		return v
	}
	ms, ok := m["models"].([]interface{})
	if !ok {
		return ""
	}
	for _, item := range ms {
		switch v := item.(type) {
		case string:
			return v
		case map[string]interface{}:
			if id, ok := v["id"].(string); ok && id != "" {
				return id
			}
			if name, ok := v["model"].(string); ok {
				return name
			}
		}
	}
	return ""
}

// collectPiSensitiveKeys walks a parsed JSON document and returns the
// names of the keys whose values look like credentials (case-insensitive
// name match). The values themselves are never retained.
func collectPiSensitiveKeys(doc interface{}) []string {
	found := []string{}
	var walk func(v interface{})
	walk = func(v interface{}) {
		switch t := v.(type) {
		case map[string]interface{}:
			for k, val := range t {
				if piSensitiveKeyPattern.MatchString(k) {
					found = append(found, k)
				}
				walk(val)
			}
		case []interface{}:
			for _, item := range t {
				walk(item)
			}
		}
	}
	walk(doc)
	return found
}

// dedupeSorted sorts and de-duplicates a string list (nil in -> empty
// out, never nil).
func dedupeSorted(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// writePiDetailJSON writes the pi detail view as JSON.
func writePiDetailJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
