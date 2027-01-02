package backend

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
)

const (
	// DefaultConsoleHostPortMin and DefaultConsoleHostPortMax are the
	// inclusive host-port range used for Docker worker console bindings when
	// DockerConfig leaves the range unset.
	DefaultConsoleHostPortMin = 10000
	DefaultConsoleHostPortMax = 20000
)

// DockerConfig holds Docker backend configuration.
type DockerConfig struct {
	WorkspacePromptDev                bool // opt in to local DV images in migration fixtures
	PromptOriginPrivateKey            string
	BubblewrapAppArmorReady           bool // Host installer loaded the agentteams-bwrap profile.
	SocketPath                        string
	WorkerImage                       string // default worker image (AGENTTEAMS_WORKER_IMAGE)
	CopawWorkerImage                  string // default copaw worker image (AGENTTEAMS_COPAW_WORKER_IMAGE)
	HermesWorkerImage                 string // default hermes worker image (AGENTTEAMS_HERMES_WORKER_IMAGE)
	OpenHumanWorkerImage              string // default openhuman worker image (AGENTTEAMS_OPENHUMAN_WORKER_IMAGE)
	QwenPawWorkerImage                string // default qwenpaw worker image (AGENTTEAMS_QWENPAW_WORKER_IMAGE)
	DeepSeekHarnessWorkerImage        string // default DeepSeek Harness worker image (AGENTTEAMS_DEEPSEEK_HARNESS_WORKER_IMAGE)
	QwenChatGPTImage, DSHChatGPTImage string
	QoderSubscriptionImage            string
	CodexWorkerImage                  string
	AntigravityImage                  string
	OpenCodeWorkerImage               string
	ClaudeCodeWorkerImage             string
	DefaultNetwork                    string // default Docker network (default "agentteams-net")
	EventRecorder                     record.EventRecorder
	// ConsoleHostPortMin/Max bound the inclusive host-port range from which
	// the Docker backend picks a port for a worker's console binding
	// (AGENTTEAMS_CONSOLE_PORT). Zero keeps the deployment defaults.
	ConsoleHostPortMin int
	ConsoleHostPortMax int
}

// DockerBackend manages worker containers via the Docker Engine API over a Unix socket.
type DockerBackend struct {
	config          DockerConfig
	client          *http.Client
	containerPrefix string
}

// NewDockerBackend creates a DockerBackend that talks to the given Docker socket.
func NewDockerBackend(config DockerConfig, containerPrefix string) *DockerBackend {
	transport := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("unix", config.SocketPath)
		},
	}
	return &DockerBackend{
		config:          config,
		client:          &http.Client{Transport: transport},
		containerPrefix: containerPrefix,
	}
}

// WithPrefix returns a shallow copy of the backend with a different container name prefix.
// The returned backend shares the same HTTP client (safe — client is read-only).
// Use WithPrefix("") to disable prefix for containers that already have full names
// (e.g. Manager containers named "agentteams-manager" rather than "agentteams-worker-X").
func (d *DockerBackend) WithPrefix(prefix string) *DockerBackend {
	cp := *d
	cp.containerPrefix = prefix
	return &cp
}

// consoleHostPortRange resolves and validates the inclusive console host-port
// range. Unset fields keep the historical 10000..20000 range so existing
// deployments and tests are unchanged.
func (c DockerConfig) consoleHostPortRange() (int, int, error) {
	minPort, maxPort := c.ConsoleHostPortMin, c.ConsoleHostPortMax
	if minPort == 0 {
		minPort = DefaultConsoleHostPortMin
	}
	if maxPort == 0 {
		maxPort = DefaultConsoleHostPortMax
	}
	if minPort < 1 || minPort > 65535 {
		return 0, 0, fmt.Errorf("invalid console host port min %d: must be within 1..65535", minPort)
	}
	if maxPort < 1 || maxPort > 65535 {
		return 0, 0, fmt.Errorf("invalid console host port max %d: must be within 1..65535", maxPort)
	}
	if minPort > maxPort {
		return 0, 0, fmt.Errorf("invalid console host port range %d-%d: min must be <= max", minPort, maxPort)
	}
	return minPort, maxPort, nil
}

// pickConsoleHostPort selects the first console host-port candidate uniformly
// from the inclusive range.
func pickConsoleHostPort(minPort, maxPort int) int {
	return minPort + rand.Intn(maxPort-minPort+1)
}

// nextConsoleHostPort returns the next untried port in the inclusive range,
// wrapping around at the upper bound. It reports false once the whole range
// has been attempted.
func nextConsoleHostPort(current, minPort, maxPort int, attempted map[int]bool) (int, bool) {
	span := maxPort - minPort + 1
	for step := 1; step < span; step++ {
		candidate := minPort + (current-minPort+step)%span
		if !attempted[candidate] {
			return candidate, true
		}
	}
	return 0, false
}

func (d *DockerBackend) Name() string                   { return "docker" }
func (d *DockerBackend) DeploymentMode() string         { return DeployLocal }
func (d *DockerBackend) NeedsCredentialInjection() bool { return false }

func (d *DockerBackend) Available(ctx context.Context) bool {
	// Check socket file exists
	if _, err := os.Stat(d.config.SocketPath); err != nil {
		return false
	}
	// Ping the Docker daemon
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pingCtx, http.MethodGet, "http://localhost/_ping", nil)
	if err != nil {
		return false
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (d *DockerBackend) Create(ctx context.Context, req CreateRequest) (*WorkerResult, error) {
	var containerName string
	if req.ContainerName != "" {
		containerName = req.ContainerName
	} else {
		prefix := d.containerPrefix
		if req.NamePrefix != "" {
			prefix = req.NamePrefix
		}
		containerName = prefix + req.Name
	}

	// Resolve effective runtime once: explicit > caller fallback > codex.
	// We do this before image fallback so all runtime-dependent decisions
	// (image, working dir, labels) see a consistent normalized value. The
	// CRD intentionally does not pin a default — see ResolveRuntime godoc.
	// Caller (worker / manager reconciler) is responsible for picking the
	// right env var for RuntimeFallback (AGENTTEAMS_DEFAULT_WORKER_RUNTIME for
	// workers, AGENTTEAMS_MANAGER_RUNTIME for managers).
	req.Runtime = ResolveRuntime(req.Runtime, req.RuntimeFallback)
	if req.Runtime == RuntimeQoder {
		return nil, fmt.Errorf("Qoder requires qoder-subscription and individual account login")
	}
	for _, mount := range req.Volumes {
		if req.Runtime == RuntimeAntigravity || SupportsWorkerDataVolume(req.Runtime) && req.Labels[v1beta1.LabelWorker] != "" {
			target := path.Clean(mount.ContainerPath)
			if target == "/" || target == "/opt" || target == workerDataPath || strings.HasPrefix(target, workerDataPath+"/") {
				return nil, fmt.Errorf("reserved Worker data mount")
			}
		}
		if strings.HasPrefix(mount.HostPath, "agentteams-native-") {
			return nil, fmt.Errorf("reserved native volume")
		}
	}
	if IsSubscription(req.Runtime) {
		if err := d.prepareNativeAccount(ctx, &req); err != nil {
			return nil, err
		}
	}

	// Default image fallback
	image := req.Image
	if image == "" {
		switch {
		case req.Runtime == RuntimeCopaw:
			image = d.config.CopawWorkerImage
		case req.Runtime == RuntimeHermes:
			image = d.config.HermesWorkerImage
		case req.Runtime == RuntimeOpenHuman:
			image = d.config.OpenHumanWorkerImage
		case req.Runtime == RuntimeQwenPaw:
			image = d.config.QwenPawWorkerImage
		case req.Runtime == RuntimeDeepSeekHarness:
			image = d.config.DeepSeekHarnessWorkerImage
		case req.Runtime == RuntimeOpenCode:
			image = d.config.OpenCodeWorkerImage
			if image == "" {
				return nil, fmt.Errorf("opencode runtime requires spec.image or AGENTTEAMS_OPENCODE_WORKER_IMAGE")
			}
		case req.Runtime == RuntimeClaudeCode:
			image = d.config.ClaudeCodeWorkerImage
			if image == "" {
				return nil, fmt.Errorf("claudecode runtime requires spec.image or AGENTTEAMS_CLAUDECODE_WORKER_IMAGE")
			}
		case req.Runtime == RuntimeCodex:
			image = d.config.CodexWorkerImage
			if image == "" {
				return nil, fmt.Errorf("codex runtime requires spec.image or AGENTTEAMS_CODEX_WORKER_IMAGE")
			}
		case req.Runtime == RuntimeOpenClaw:
			image = d.config.WorkerImage
		}
	}
	if image == "" {
		return nil, fmt.Errorf("no image configured for runtime %q", req.Runtime)
	}
	req.Image = image

	// Default network fallback
	if req.Network == "" && d.config.DefaultNetwork != "" {
		req.Network = d.config.DefaultNetwork
	}

	// Inject or project the SA token for worker-to-controller authentication
	// (embedded mode). File projection keeps the bearer token out of container
	// metadata and lets the controller replace it without recreating the worker.
	if req.AuthToken != "" {
		if req.Env == nil {
			req.Env = make(map[string]string)
		}
		if req.AuthTokenFile != "" {
			if path.Clean(req.AuthTokenFile) != DefaultAuthTokenFile {
				return nil, fmt.Errorf("unsupported auth token file path %q", req.AuthTokenFile)
			}
			delete(req.Env, "AGENTTEAMS_AUTH_TOKEN")
			req.Env["AGENTTEAMS_AUTH_TOKEN_FILE"] = req.AuthTokenFile
			containerDir := path.Dir(path.Clean(req.AuthTokenFile))
			req.Volumes = append(req.Volumes, VolumeMount{
				HostPath:      dockerAuthVolumeName(containerName),
				ContainerPath: containerDir,
				ReadOnly:      false,
			})
		} else {
			req.Env["AGENTTEAMS_AUTH_TOKEN"] = req.AuthToken
		}
	}
	if req.ControllerURL != "" {
		req.Env["AGENTTEAMS_CONTROLLER_URL"] = req.ControllerURL
	}

	// Infer WorkingDir from HOME env if not set
	if req.WorkingDir == "" {
		if home, ok := req.Env["HOME"]; ok {
			req.WorkingDir = home
		}
	}

	// Ensure image is available locally, pull if needed
	inspected, err := d.ensureImage(ctx, req.Image)
	if err != nil {
		return nil, err
	}

	// Only the operator-configured Harness images may select a host profile.
	cfg := &d.config
	applyBwrap := false
	// The native account gate has already checked the operator's image.
	// Only execution Workers need namespace setup. Command approval stays
	// in the Harness and follows the current member's ask/allow policy.
	role := req.Env["AGENTTEAMS_AGENT_ROLE"]
	projectWorker := req.Runtime == RuntimeAntigravity && req.Labels[v1beta1.LabelWorker] != "" &&
		(role == "" || role == "worker" || role == "standalone" || role == "remote-member") &&
		inspected.Config.Labels["io.agentteams.harness.bwrap"] == "1"
	if projectWorker {
		req.Image = inspected.ID
		applyBwrap = cfg.BubblewrapAppArmorReady
	}
	if !applyBwrap && cfg.BubblewrapAppArmorReady && (slices.Contains([]string{
		cfg.WorkerImage, cfg.CopawWorkerImage, cfg.QwenPawWorkerImage, cfg.HermesWorkerImage,
		cfg.OpenHumanWorkerImage, cfg.DeepSeekHarnessWorkerImage, cfg.ClaudeCodeWorkerImage,
		cfg.CodexWorkerImage, cfg.OpenCodeWorkerImage,
	}, req.Image) || (req.Image == inspected.ID && d.matchesConfiguredHarnessImage(ctx, req.Runtime, req.Image, inspected.ID))) {
		applyBwrap, err = d.imageUsesBubblewrap(ctx, inspected)
		if err != nil {
			return nil, fmt.Errorf("inspect Bubblewrap support in %s: %w", req.Image, err)
		}
		// Use the exact inspected image even if the local tag is updated concurrently.
		req.Image = inspected.ID
	}
	prepareData := false
	if SupportsWorkerDataVolume(req.Runtime) && req.Labels[v1beta1.LabelWorker] != "" {
		volumeName := containerName + "-volume"
		if IsSubscription(req.Runtime) {
			// Never let a replacement member inherit a namesake's project or toolchain.
			// prepareNativeAccount has already validated the resource UID.
			volumeName = nativeVolume(req.Runtime, string(req.Owner.GetUID())) + "-volume"
		}
		// Docker reuses an existing local volume with this name on replacement.
		// Create explicitly so a volume-only failure does not block container startup.
		if err := d.ensureWorkerVolume(ctx, volumeName); err != nil {
			message := fmt.Sprintf("Starting Worker %s without persistent Docker volume %s: %v", req.Name, volumeName, err)
			log.Printf("[WARN] [Docker] %s", message)
			if owner, ok := req.Owner.(runtime.Object); ok && cfg.EventRecorder != nil {
				cfg.EventRecorder.Event(owner, corev1.EventTypeWarning, "WorkerVolumeCreateFailed", message)
			}
		} else {
			req.Volumes = append(req.Volumes, VolumeMount{HostPath: volumeName, ContainerPath: workerDataPath})
			if req.Env == nil {
				req.Env = make(map[string]string)
			}
			prepareData = true
			for key, value := range workerCacheEnv(req.Env) {
				req.Env[key] = value
			}
			if projectWorker {
				req.Env["AGENTTEAMS_AGY_PROJECT_EXEC"] = "1"
			}
		}
	}
	promptSigner := d.preparePromptSigner(ctx, &req, containerName, inspected)

	// Detect console port from env (for CoPaw workers)
	consolePort := ""
	if req.Env != nil {
		consolePort = firstNonEmptyTrimmed(req.Env["AGENTTEAMS_CONSOLE_PORT"])
	}

	// Pick a random host port for console binding within the configured
	// inclusive range. Zero-valued DockerConfig fields keep the historical
	// 10000..20000 range.
	hostPort := 0
	portMin, portMax := 0, 0
	attemptedPorts := map[int]bool{}
	if consolePort != "" {
		var rangeErr error
		portMin, portMax, rangeErr = d.config.consoleHostPortRange()
		if rangeErr != nil {
			return nil, rangeErr
		}
		hostPort = pickConsoleHostPort(portMin, portMax)
		attemptedPorts[hostPort] = true
	}

	const maxPortRetries = 10
	for attempt := 0; ; attempt++ {
		payload := d.buildCreatePayload(req, consolePort, hostPort, applyBwrap)
		if projectWorker && req.Env["AGENTTEAMS_AGY_PROJECT_EXEC"] == "1" {
			payload.HostConfig.SecurityOpt = append(payload.HostConfig.SecurityOpt, "seccomp="+antigravitySeccomp)
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("marshal create payload: %w", err)
		}

		containerID, err := d.doCreate(ctx, containerName, body, req.Labels[RuntimeHandoffLabel] == "")
		if err != nil {
			return nil, err
		}
		if prepareData {
			if err := d.prepareWorkerData(ctx, containerID, workerDataUID(req.Runtime)); err != nil {
				_, _ = d.dockerInstanceRequest(ctx, http.MethodDelete, containerID, "?force=true")
				return nil, fmt.Errorf("prepare Worker data directories: %w", err)
			}
		}
		if req.AuthToken != "" && req.AuthTokenFile != "" {
			if err := d.writeContainerFile(ctx, containerID, req.AuthTokenFile, req.AuthToken); err != nil {
				if req.Labels[RuntimeHandoffLabel] != "" {
					_, _ = d.dockerInstanceRequest(ctx, http.MethodDelete, containerID, "?force=true")
				} else {
					_ = d.Delete(ctx, req.Name)
				}
				return nil, fmt.Errorf("project auth token: %w", err)
			}
		}
		if promptSigner {
			if err := d.startPromptSigner(ctx, containerName, req.Name); err != nil {
				_, _ = d.dockerInstanceRequest(ctx, http.MethodDelete, containerID, "?force=true")
				_ = d.stopPromptSigner(ctx, containerName)
				return nil, fmt.Errorf("start Worker prompt signer: %w", err)
			}
		}

		// Start the container
		startErr := d.startContainer(ctx, containerID)
		if startErr == nil {
			result := &WorkerResult{
				Name:           req.Name,
				Backend:        "docker",
				DeploymentMode: DeployLocal,
				Status:         StatusRunning,
				ContainerID:    containerID,
				RawStatus:      "running",
			}
			if consolePort != "" && hostPort > 0 {
				result.ConsoleHostPort = strconv.Itoa(hostPort)
				log.Printf("[Docker] Console: container port %s -> host port %d", consolePort, hostPort)
			}
			return result, nil
		}

		// Check if start failed due to port conflict — retry with a different
		// port inside the configured range (wrapping at the upper bound).
		errMsg := startErr.Error()
		if consolePort != "" &&
			(strings.Contains(errMsg, "already allocated") ||
				strings.Contains(errMsg, "address already in use") ||
				strings.Contains(errMsg, "port is already")) {
			if attempt >= maxPortRetries {
				if req.Labels[RuntimeHandoffLabel] != "" {
					_, _ = d.dockerInstanceRequest(ctx, http.MethodDelete, containerID, "?force=true")
				} else {
					_ = d.Delete(ctx, req.Name)
				}
				return nil, fmt.Errorf("start after create: %w (console host port retries exhausted after %d attempts in range %d-%d)", startErr, attempt+1, portMin, portMax)
			}
			nextPort, ok := nextConsoleHostPort(hostPort, portMin, portMax, attemptedPorts)
			if !ok {
				if req.Labels[RuntimeHandoffLabel] != "" {
					_, _ = d.dockerInstanceRequest(ctx, http.MethodDelete, containerID, "?force=true")
				} else {
					_ = d.Delete(ctx, req.Name)
				}
				return nil, fmt.Errorf("start after create: %w (console host port range %d-%d exhausted after %d attempts)", startErr, portMin, portMax, attempt+1)
			}
			log.Printf("[Docker] Host port %d in use, retrying with %d...", hostPort, nextPort)
			hostPort = nextPort
			attemptedPorts[hostPort] = true
			// Clean up the container we just created
			if req.Labels[RuntimeHandoffLabel] != "" {
				_, _ = d.dockerInstanceRequest(ctx, http.MethodDelete, containerID, "?force=true")
			} else {
				_ = d.Delete(ctx, req.Name)
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}

		return nil, fmt.Errorf("start after create: %w", startErr)
	}
}

func (d *DockerBackend) ensureWorkerVolume(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(map[string]string{"Name": name}); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/volumes/create", &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("Docker API status %d: %s", resp.StatusCode, strings.TrimSpace(string(message)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func dockerAuthVolumeName(containerName string) string {
	return containerName + "-auth"
}

func (d *DockerBackend) writeContainerFile(ctx context.Context, containerName, filePath, content string) error {
	uid, gid, err := d.containerAuthOwner(ctx, containerName)
	if err != nil {
		return fmt.Errorf("resolve auth token owner: %w", err)
	}
	return d.writeContainerFileWithMode(ctx, containerName, filePath, content, 0400, uid, gid)
}

func (d *DockerBackend) containerAuthOwner(ctx context.Context, container string) (int, int, error) {
	endpoint := "http://localhost/containers/" + url.PathEscape(container)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/json", nil)
	if err != nil {
		return 0, 0, err
	}
	response, err := d.client.Do(request)
	if err != nil {
		return 0, 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("inspect container user: HTTP %d", response.StatusCode)
	}
	var inspect struct {
		Config struct {
			User   string
			Labels map[string]string
		}
	}
	if err := json.NewDecoder(response.Body).Decode(&inspect); err != nil {
		return 0, 0, err
	}
	// The subscription supervisor runs as root, but the bridge and agt run
	// as the member. Project both initial and rotated SA tokens for that UID.
	if inspect.Config.Labels[v1beta1.LabelRuntime] == RuntimeQoderSubscription {
		return 10301, 10301, nil
	}
	if inspect.Config.Labels[v1beta1.LabelRuntime] == RuntimeChatGPT || BrowserSubscription(inspect.Config.Labels[v1beta1.LabelRuntime]) {
		return 10302, 10302, nil
	}
	if inspect.Config.User == "" {
		return 0, 0, nil
	}

	account, group, explicitGroup := strings.Cut(inspect.Config.User, ":")
	uid, uidErr := dockerAccountID(account)
	gid, gidErr := dockerAccountID(group)
	if uidErr != nil || !explicitGroup {
		// Archive reads work before the container starts, when Docker Exec
		// cannot resolve the image's named user or its default group.
		passwd, err := d.readDockerAccountFile(ctx, endpoint, "/etc/passwd")
		if err != nil && (uidErr != nil || !os.IsNotExist(err)) {
			return 0, 0, err
		}
		for _, line := range strings.Split(passwd, "\n") {
			fields := strings.Split(line, ":")
			if len(fields) < 4 || (fields[0] != account && (uidErr != nil || fields[2] != strconv.Itoa(uid))) {
				continue
			}
			uid, uidErr = dockerAccountID(fields[2])
			if !explicitGroup {
				gid, gidErr = dockerAccountID(fields[3])
			}
			break
		}
	}
	if uidErr != nil {
		return 0, 0, fmt.Errorf("container user %q could not be resolved", account)
	}
	if explicitGroup && gidErr != nil {
		groups, err := d.readDockerAccountFile(ctx, endpoint, "/etc/group")
		if err != nil {
			return 0, 0, err
		}
		for _, line := range strings.Split(groups, "\n") {
			fields := strings.Split(line, ":")
			if len(fields) >= 3 && fields[0] == group {
				gid, gidErr = dockerAccountID(fields[2])
				break
			}
		}
		if gidErr != nil {
			return 0, 0, fmt.Errorf("container group %q could not be resolved", group)
		}
	}
	return uid, gid, nil
}

func dockerAccountID(raw string) (int, error) {
	id, err := strconv.ParseUint(raw, 10, 32)
	return int(id), err
}

func (d *DockerBackend) readDockerAccountFile(ctx context.Context, endpoint, file string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/archive?path="+url.QueryEscape(file), nil)
	if err != nil {
		return "", err
	}
	response, err := d.client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return "", os.ErrNotExist
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("read container %s: HTTP %d", file, response.StatusCode)
	}
	archive := tar.NewReader(response.Body)
	header, err := archive.Next()
	if err != nil {
		return "", err
	}
	if header.Name != path.Base(file) || header.Typeflag != tar.TypeReg || header.Size > 1<<20 {
		return "", fmt.Errorf("unexpected container account archive for %s", file)
	}
	data, err := io.ReadAll(archive)
	return string(data), err
}

func (d *DockerBackend) writeContainerFileWithMode(ctx context.Context, containerName, filePath, content string, mode int64, uid, gid int) error {
	cleanPath := path.Clean(filePath)
	if !path.IsAbs(cleanPath) || cleanPath == "/" || path.Base(cleanPath) == "." {
		return fmt.Errorf("invalid container file path %q", filePath)
	}

	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	data := []byte(content)
	if err := tw.WriteHeader(&tar.Header{
		Name: path.Base(cleanPath),
		Mode: mode,
		Size: int64(len(data)),
		Uid:  uid,
		Gid:  gid,
	}); err != nil {
		return fmt.Errorf("write archive header: %w", err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("write archive content: %w", err)
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close archive: %w", err)
	}

	return d.uploadArchive(ctx, containerName, path.Dir(cleanPath), archive.Bytes(), false)
}

// Prepare only the directory entries on the mounted volume before startup.
// Never replace a non-directory or recursively change existing contents.
func (d *DockerBackend) prepareWorkerData(ctx context.Context, id string, uid int) error {
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, dir := range workerDataDirs {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: dir, Mode: 0750, Uid: uid, Gid: uid}); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return d.uploadArchive(ctx, id, workerDataPath, archive.Bytes(), true)
}

func (d *DockerBackend) uploadArchive(ctx context.Context, containerName, dir string, data []byte, dirsOnly bool) error {
	u := fmt.Sprintf("http://localhost/containers/%s/archive?path=%s", url.PathEscape(containerName), url.QueryEscape(dir))
	if dirsOnly {
		u += "&noOverwriteDirNonDir=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("build archive request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-tar")
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("docker archive upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("docker archive upload failed (status %d): %s", resp.StatusCode, string(body))
	}
	return nil
}

// ProjectAuthToken atomically replaces the token file mounted into a running
// Docker worker. The temporary file is written through the Docker archive API,
// then renamed inside the container so readers never observe partial content.
func (d *DockerBackend) ProjectAuthToken(ctx context.Context, name, token string) error {
	if token == "" {
		return fmt.Errorf("project auth token for %s: empty token", name)
	}
	containerName := d.containerPrefix + name
	nextPath := DefaultAuthTokenFile + ".next"
	if err := d.writeContainerFile(ctx, containerName, nextPath, token); err != nil {
		return fmt.Errorf("write next auth token: %w", err)
	}
	// The private mount's parent directory is managed by Docker as root.
	command := []string{"mv", "-f", nextPath, DefaultAuthTokenFile}
	if err := d.execContainer(ctx, containerName, "0:0", command); err != nil {
		return fmt.Errorf("activate next auth token: %w", err)
	}
	return nil
}

func (d *DockerBackend) execContainer(ctx context.Context, containerName, user string, command []string) error {
	payload, err := json.Marshal(struct {
		AttachStdout bool     `json:"AttachStdout"`
		AttachStderr bool     `json:"AttachStderr"`
		Cmd          []string `json:"Cmd"`
		User         string   `json:"User,omitempty"`
	}{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          command,
		User:         user,
	})
	if err != nil {
		return fmt.Errorf("marshal exec payload: %w", err)
	}
	u := fmt.Sprintf("http://localhost/containers/%s/exec", url.PathEscape(containerName))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build exec create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("docker exec create: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("docker exec create failed (status %d): %s", resp.StatusCode, string(body))
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		return fmt.Errorf("parse docker exec response: %w", err)
	}
	if created.ID == "" {
		return fmt.Errorf("parse docker exec response: missing Id")
	}

	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("http://localhost/exec/%s/start", url.PathEscape(created.ID)),
		strings.NewReader(`{"Detach":false,"Tty":false}`))
	if err != nil {
		return fmt.Errorf("build exec start request: %w", err)
	}
	startReq.Header.Set("Content-Type", "application/json")
	startResp, err := d.client.Do(startReq)
	if err != nil {
		return fmt.Errorf("docker exec start: %w", err)
	}
	startBody, _ := io.ReadAll(startResp.Body)
	startResp.Body.Close()
	if startResp.StatusCode != http.StatusOK && startResp.StatusCode != http.StatusCreated {
		return fmt.Errorf("docker exec start failed (status %d): %s", startResp.StatusCode, string(startBody))
	}

	inspectReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("http://localhost/exec/%s/json", url.PathEscape(created.ID)), nil)
	if err != nil {
		return fmt.Errorf("build exec inspect request: %w", err)
	}
	inspectResp, err := d.client.Do(inspectReq)
	if err != nil {
		return fmt.Errorf("docker exec inspect: %w", err)
	}
	inspectBody, _ := io.ReadAll(inspectResp.Body)
	inspectResp.Body.Close()
	if inspectResp.StatusCode != http.StatusOK {
		return fmt.Errorf("docker exec inspect failed (status %d): %s", inspectResp.StatusCode, string(inspectBody))
	}
	var inspected struct {
		Running  bool `json:"Running"`
		ExitCode int  `json:"ExitCode"`
	}
	if err := json.Unmarshal(inspectBody, &inspected); err != nil {
		return fmt.Errorf("parse docker exec inspect: %w", err)
	}
	if inspected.Running {
		return fmt.Errorf("docker exec still running")
	}
	if inspected.ExitCode != 0 {
		return fmt.Errorf("docker exec exited with code %d", inspected.ExitCode)
	}
	return nil
}

// Exec implements WorkerExecBackend: runs a command in the worker
// container and captures stdout/stderr and the exit code. Synchronous;
// bounded by a GNU timeout process inside the container (included in managed
// Worker images). KILL targets the process group: TERM can leave an ignoring
// child alive when its parent exits first. The HTTP deadline leaves time for
// Docker to report completion before callers release installation busy state.
func (d *DockerBackend) Exec(ctx context.Context, name string, command []string, timeout time.Duration) (string, string, int, error) {
	return d.execByID(ctx, d.containerPrefix+name, command, timeout, "")
}

func (d *DockerBackend) execByID(ctx context.Context, containerName string, command []string, timeout time.Duration, input string) (string, string, int, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	seconds := strconv.FormatFloat(timeout.Seconds(), 'f', 9, 64) + "s"
	command = append([]string{"timeout", "--signal=KILL", "--", seconds}, command...)
	ctx, cancel := context.WithTimeout(ctx, timeout+2*time.Second)
	defer cancel()

	payload, err := json.Marshal(struct {
		AttachStdin  bool     `json:"AttachStdin,omitempty"`
		AttachStdout bool     `json:"AttachStdout"`
		AttachStderr bool     `json:"AttachStderr"`
		Cmd          []string `json:"Cmd"`
	}{AttachStdin: input != "", AttachStdout: true, AttachStderr: true, Cmd: command})
	if err != nil {
		return "", "", 0, fmt.Errorf("marshal exec payload: %w", err)
	}
	u := fmt.Sprintf("http://localhost/containers/%s/exec", url.PathEscape(containerName))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return "", "", 0, fmt.Errorf("build exec request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return "", "", 0, fmt.Errorf("docker exec create: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", "", 0, fmt.Errorf("docker exec create failed (status %d): %s", resp.StatusCode, string(body))
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		return "", "", 0, fmt.Errorf("parse docker exec response: %w", err)
	}
	if created.ID == "" {
		return "", "", 0, fmt.Errorf("docker exec response: missing Id")
	}

	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("http://localhost/exec/%s/start", url.PathEscape(created.ID)),
		strings.NewReader(`{"Detach":false,"Tty":false}`))
	if err != nil {
		return "", "", 0, fmt.Errorf("build exec start request: %w", err)
	}
	startReq.Header.Set("Content-Type", "application/json")
	if input != "" {
		startReq.Header.Set("Connection", "Upgrade")
		startReq.Header.Set("Upgrade", "tcp")
	}
	startResp, err := d.client.Do(startReq)
	if err != nil {
		return "", "", 0, fmt.Errorf("docker exec start: %w", err)
	}
	if input != "" {
		stream, ok := startResp.Body.(io.ReadWriteCloser)
		if !ok || startResp.StatusCode != http.StatusSwitchingProtocols {
			startResp.Body.Close()
			return "", "", 0, fmt.Errorf("docker stdin unavailable")
		}
		stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
		defer stop()
		if _, err := io.WriteString(stream, input+"\n"); err != nil {
			stream.Close()
			return "", "", 0, fmt.Errorf("docker stdin failed")
		}
	}
	stdout, stderr, streamErr := readDockerExecStream(startResp.Body)
	startResp.Body.Close()
	if streamErr != nil {
		return "", "", 0, fmt.Errorf("docker exec stream: %w", streamErr)
	}
	if input == "" && startResp.StatusCode != http.StatusOK && startResp.StatusCode != http.StatusCreated {
		return stdout, stderr, 0, fmt.Errorf("docker exec start failed (status %d)", startResp.StatusCode)
	}

	inspectReq, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("http://localhost/exec/%s/json", url.PathEscape(created.ID)), nil)
	if err != nil {
		return "", "", 0, fmt.Errorf("build exec inspect request: %w", err)
	}
	inspectResp, err := d.client.Do(inspectReq)
	if err != nil {
		return "", "", 0, fmt.Errorf("docker exec inspect: %w", err)
	}
	inspectBody, _ := io.ReadAll(inspectResp.Body)
	inspectResp.Body.Close()
	if inspectResp.StatusCode != http.StatusOK {
		return stdout, stderr, 0, fmt.Errorf("docker exec inspect failed (status %d): %s", inspectResp.StatusCode, string(inspectBody))
	}
	var inspected struct {
		Running  bool `json:"Running"`
		ExitCode int  `json:"ExitCode"`
	}
	if err := json.Unmarshal(inspectBody, &inspected); err != nil {
		return "", "", 0, fmt.Errorf("parse docker exec inspect: %w", err)
	}
	if inspected.Running {
		return stdout, stderr, 0, fmt.Errorf("docker exec still running")
	}
	if inspected.ExitCode == 137 {
		// Preserve the old timeout error contract: settings callers must not
		// interpret an interrupted read as an absent file and overwrite it.
		return stdout, stderr, inspected.ExitCode, fmt.Errorf("worker command timed out or was killed (exit 137)")
	}
	return stdout, stderr, inspected.ExitCode, nil
}

// WriteFile implements WorkerExecBackend: atomically replaces a file inside
// the worker container (tmp file + rename, same pattern as the auth-token
// projection). The resulting file mode is 0600 so worker processes can keep
// updating it (e.g. CLI auth flows writing credentials back).
func (d *DockerBackend) WriteFile(ctx context.Context, name, filePath, content string) error {
	containerName := d.containerPrefix + name
	// Docker's archive upload 404s when the parent directory does not yet
	// exist in the container (first-ever write, e.g. ~/.qwen/settings.json
	// before the CLI has run once) — field-verified on the Pi embedded
	// stack, 2026-10-11. WriteFile is only used against running workers,
	// so a container exec is safe here (NOT in writeContainerFileWithMode:
	// the Create-path auth-token projection runs before the container
	// starts, where exec 409s).
	if dir := path.Dir(path.Clean(filePath)); dir != "/" {
		if err := d.execContainer(ctx, containerName, "", []string{"mkdir", "-p", dir}); err != nil {
			return fmt.Errorf("prepare parent dir for %s: %w", filePath, err)
		}
	}
	nextPath := filePath + ".next"
	if err := d.writeContainerFileWithMode(ctx, containerName, nextPath, content, 0600, 0, 0); err != nil {
		return fmt.Errorf("write next file: %w", err)
	}
	if err := d.execContainer(ctx, containerName, "", []string{"mv", "-f", nextPath, filePath}); err != nil {
		return fmt.Errorf("activate next file: %w", err)
	}
	return nil
}

// readDockerExecStream demultiplexes a docker exec start stream (Tty=false):
// frames are [8-byte header][payload] where the header is
// [stream, 0, 0, 0, size1, size2, size3, size4] with the size big-endian.
func readDockerExecStream(r io.Reader) (string, string, error) {
	var out, errBuf bytes.Buffer
	header := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, header); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return out.String(), errBuf.String(), nil
			}
			return "", "", fmt.Errorf("read exec stream header: %w", err)
		}
		size := int(binary.BigEndian.Uint32(header[4:8]))
		if size == 0 {
			continue
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(r, payload); err != nil {
			return "", "", fmt.Errorf("read exec stream payload: %w", err)
		}
		switch header[0] {
		case 1:
			out.Write(payload)
		case 2:
			errBuf.Write(payload)
		default:
			// unknown stream — ignore
		}
	}
}

// doCreate sends the container create request to Docker, handling conflict by
// deleting the existing container and retrying once.
func (d *DockerBackend) doCreate(ctx context.Context, containerName string, body []byte, replaceConflict bool) (string, error) {
	for retry := 0; retry < 2; retry++ {
		u := fmt.Sprintf("http://localhost/containers/create?name=%s", url.QueryEscape(containerName))
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(string(body)))
		if err != nil {
			return "", fmt.Errorf("build create request: %w", err)
		}
		httpReq.Header.Set("Content-Type", "application/json")

		resp, err := d.client.Do(httpReq)
		if err != nil {
			return "", fmt.Errorf("docker create: %w", err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode == http.StatusConflict && replaceConflict && retry == 0 {
			// Remove existing container and retry once
			log.Printf("[Docker] Container %s already exists, removing before recreate", containerName)
			// Extract worker name from container name
			name := strings.TrimPrefix(containerName, d.containerPrefix)
			if err := d.Delete(ctx, name); err != nil {
				return "", fmt.Errorf("delete existing container: %w", err)
			}
			time.Sleep(1 * time.Second)
			continue
		}
		if resp.StatusCode == http.StatusConflict {
			return "", fmt.Errorf("%w: container %q", ErrConflict, containerName)
		}
		if resp.StatusCode != http.StatusCreated {
			return "", fmt.Errorf("docker create failed (status %d): %s", resp.StatusCode, string(respBody))
		}

		var createResp struct {
			ID string `json:"Id"`
		}
		if err := json.Unmarshal(respBody, &createResp); err != nil {
			return "", fmt.Errorf("parse create response: %w", err)
		}
		return createResp.ID, nil
	}
	return "", fmt.Errorf("docker create: exhausted retries")
}

func (d *DockerBackend) Delete(ctx context.Context, name string) error {
	containerName := d.containerPrefix + name
	u := fmt.Sprintf("http://localhost/containers/%s?force=true", url.PathEscape(containerName))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("docker delete: %w", err)
	}
	if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return fmt.Errorf("docker delete failed (status %d): %s", resp.StatusCode, string(body))
	}
	resp.Body.Close()
	if d.config.PromptOriginPrivateKey != "" {
		if err := d.stopPromptSigner(ctx, containerName); err != nil {
			return err
		}
		if err := d.deleteDockerVolume(ctx, dockerPromptSignerName(containerName)); err != nil {
			return err
		}
	}
	return d.deleteAuthVolume(ctx, containerName)
}

func (d *DockerBackend) deleteAuthVolume(ctx context.Context, containerName string) error {
	return d.deleteDockerVolume(ctx, dockerAuthVolumeName(containerName))
}

func (d *DockerBackend) deleteDockerVolume(ctx context.Context, volume string) error {
	u := fmt.Sprintf("http://localhost/volumes/%s", url.PathEscape(volume))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return fmt.Errorf("build auth volume delete request: %w", err)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("docker auth volume delete: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("docker auth volume delete failed (status %d): %s", resp.StatusCode, string(body))
}

func (d *DockerBackend) Start(ctx context.Context, name string) error {
	containerName := d.containerPrefix + name
	if err := d.startContainer(ctx, containerName); err != nil {
		if strings.Contains(err.Error(), "status 404") {
			return fmt.Errorf("%w: worker %q", ErrNotFound, name)
		}
		return err
	}
	return nil
}

func (d *DockerBackend) Stop(ctx context.Context, name string) error {
	containerName := d.containerPrefix + name
	u := fmt.Sprintf("http://localhost/containers/%s/stop?t=10", url.PathEscape(containerName))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("docker stop: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: worker %q", ErrNotFound, name)
	}
	if resp.StatusCode == http.StatusNotModified {
		return nil // already stopped
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("docker stop failed (status %d): %s", resp.StatusCode, string(body))
	}
	return nil
}

func (d *DockerBackend) Status(ctx context.Context, name string) (*WorkerResult, error) {
	containerName := d.containerPrefix + name
	u := fmt.Sprintf("http://localhost/containers/%s/json", url.PathEscape(containerName))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker inspect: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return &WorkerResult{
			Name:           name,
			Backend:        "docker",
			DeploymentMode: DeployLocal,
			Status:         StatusNotFound,
		}, nil
	}

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker inspect failed (status %d): %s", resp.StatusCode, string(body))
	}

	var inspectResp struct {
		ID     string `json:"Id"`
		Image  string `json:"Image"`
		Config struct {
			Labels map[string]string `json:"Labels"`
			Env    []string          `json:"Env"`
		} `json:"Config"`
		State struct {
			Status    string `json:"Status"`
			StartedAt string `json:"StartedAt"`
			PID       *int   `json:"Pid"`
			Running   *bool  `json:"Running"`
			OOMKilled bool   `json:"OOMKilled"`
			ExitCode  int    `json:"ExitCode"`
		} `json:"State"`
	}
	if err := json.Unmarshal(body, &inspectResp); err != nil {
		return nil, fmt.Errorf("parse inspect response: %w", err)
	}

	instanceID := ""
	if inspectResp.ID != "" && inspectResp.State.StartedAt != "" {
		instanceID = inspectResp.ID + "/" + inspectResp.State.StartedAt
	}
	status := normalizeDockerStatus(inspectResp.State.Status)
	var message string
	if status == StatusStopped {
		if inspectResp.State.OOMKilled {
			message = "Container ran out of memory (OOMKilled)."
		} else if inspectResp.State.ExitCode != 0 {
			message = fmt.Sprintf("Container exited with code %d.", inspectResp.State.ExitCode)
		}
	}
	var agentRole, teamName string
	for _, entry := range inspectResp.Config.Env {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "AGENTTEAMS_AGENT_ROLE":
			agentRole = value
		case "AGENTTEAMS_TEAM_NAME":
			teamName = value
		}
	}
	return &WorkerResult{
		Name:                name,
		Backend:             "docker",
		DeploymentMode:      DeployLocal,
		ImageID:             inspectResp.Image,
		Status:              status,
		Message:             message,
		ContainerID:         inspectResp.ID,
		InstanceID:          instanceID,
		Runtime:             inspectResp.Config.Labels[v1beta1.LabelRuntime],
		AgentRole:           agentRole,
		TeamName:            teamName,
		HandoffLabel:        inspectResp.Config.Labels[RuntimeHandoffLabel],
		HandoffSpecHash:     inspectResp.Config.Labels[RuntimeHandoffSpecLabel],
		dockerProcessExited: inspectResp.State.PID != nil && *inspectResp.State.PID == 0 && inspectResp.State.Running != nil && !*inspectResp.State.Running,
		RawStatus:           inspectResp.State.Status,
	}, nil
}

// --- internal helpers ---

type dockerImageInfo struct {
	ID     string `json:"Id"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

func (d *DockerBackend) inspectImage(ctx context.Context, image string) (*dockerImageInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/images/"+image+"/json", nil)
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker inspect %s: HTTP %d", image, resp.StatusCode)
	}
	var info dockerImageInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nil, err
	}
	if info.ID == "" {
		return nil, fmt.Errorf("docker inspect %s returned an empty image ID", image)
	}
	return &info, nil
}

// DefaultWorkerImageID resolves the configured image before replacing a
// container. An explicitly pinned Worker never uses this fallback.
func (d *DockerBackend) DefaultWorkerImageID(ctx context.Context, runtime string) (string, error) {
	image := d.HandoffTargetImage(runtime)
	if image == "" {
		return "", nil
	}
	info, err := d.ensureImage(ctx, image)
	if err != nil {
		return "", err
	}
	return info.ID, nil
}

// ensureImage returns local image metadata, pulling a missing image first.
func (d *DockerBackend) ensureImage(ctx context.Context, image string) (*dockerImageInfo, error) {
	info, err := d.inspectImage(ctx, image)
	if err != nil || info != nil {
		return info, err
	}
	// Pull the image
	log.Printf("[Docker] Image not found locally, pulling: %s", image)
	pullURL := fmt.Sprintf("http://localhost/images/create?fromImage=%s", url.QueryEscape(image))
	pullReq, err := http.NewRequestWithContext(ctx, http.MethodPost, pullURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build image pull request: %w", err)
	}
	pullResp, err := d.client.Do(pullReq)
	if err != nil {
		return nil, fmt.Errorf("docker image pull: %w", err)
	}
	defer pullResp.Body.Close()
	// Daemon responses can include sensitive registry details. Only expose the
	// image reference and HTTP status in the Worker status message.
	if pullResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker image pull %s failed (status %d)", image, pullResp.StatusCode)
	}
	// Wait for the progress stream to finish, then verify the requested tag.
	if _, err := io.Copy(io.Discard, pullResp.Body); err != nil {
		return nil, fmt.Errorf("docker image pull %s interrupted: %w", image, err)
	}

	info, err = d.inspectImage(ctx, image)
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, fmt.Errorf("failed to pull image %s", image)
	}
	log.Printf("[Docker] Image pulled successfully: %s", image)
	return info, nil
}

func (d *DockerBackend) startContainer(ctx context.Context, nameOrID string) error {
	u := fmt.Sprintf("http://localhost/containers/%s/start", url.PathEscape(nameOrID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("docker start: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return nil // already running
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("docker start failed (status 404): container not found")
	}
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("docker start failed (status %d): %s", resp.StatusCode, string(body))
	}
	return nil
}

// dockerCreatePayload is the Docker Engine API container create body.
type dockerCreatePayload struct {
	Image            string                  `json:"Image"`
	Entrypoint       []string                `json:"Entrypoint,omitempty"`
	Healthcheck      *dockerHealthcheck      `json:"Healthcheck,omitempty"`
	Env              []string                `json:"Env,omitempty"`
	WorkingDir       string                  `json:"WorkingDir,omitempty"`
	ExposedPorts     map[string]struct{}     `json:"ExposedPorts,omitempty"`
	HostConfig       *dockerHostConfig       `json:"HostConfig,omitempty"`
	NetworkingConfig *dockerNetworkingConfig `json:"NetworkingConfig,omitempty"`
	Labels           map[string]string       `json:"Labels,omitempty"`
}

type dockerHealthcheck struct {
	Test []string `json:"Test"`
}

type dockerHostConfig struct {
	NetworkMode   string                         `json:"NetworkMode,omitempty"`
	ExtraHosts    []string                       `json:"ExtraHosts,omitempty"`
	Binds         []string                       `json:"Binds,omitempty"`
	PortBindings  map[string][]dockerPortBinding `json:"PortBindings,omitempty"`
	RestartPolicy *dockerRestartPolicy           `json:"RestartPolicy,omitempty"`
	SecurityOpt   []string                       `json:"SecurityOpt,omitempty"`
}

type dockerRestartPolicy struct {
	Name string `json:"Name"`
}

type dockerNetworkingConfig struct {
	EndpointsConfig map[string]*dockerEndpointSettings `json:"EndpointsConfig,omitempty"`
}

type dockerEndpointSettings struct {
	Aliases []string `json:"Aliases,omitempty"`
}

type dockerPortBinding struct {
	HostIP   string `json:"HostIp,omitempty"`
	HostPort string `json:"HostPort"`
}

// Older published images have no capability label. Inspect their filesystem
// through an unstarted container, without executing the image's entrypoint.
func (d *DockerBackend) imageUsesBubblewrap(ctx context.Context, info *dockerImageInfo) (bool, error) {
	if value, ok := info.Config.Labels["io.agentteams.harness.bwrap"]; ok {
		return value == "1", nil
	}
	body, err := json.Marshal(dockerCreatePayload{Image: info.ID, HostConfig: &dockerHostConfig{NetworkMode: "none"}})
	if err != nil {
		return false, err
	}
	id, err := d.doCreate(ctx, "", body, false)
	if err != nil {
		return false, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if status, err := d.dockerInstanceRequest(cleanup, http.MethodDelete, id, "?v=true"); err != nil || (status != http.StatusNoContent && status != http.StatusNotFound) {
			log.Printf("[Docker] Could not remove image probe %s (HTTP %d): %v", id, status, err)
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "http://localhost/containers/"+url.PathEscape(id)+"/archive?path=/usr/bin/bwrap", nil)
	if err != nil {
		return false, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("stat /usr/bin/bwrap: HTTP %d", resp.StatusCode)
	}
	var stat struct{ Mode os.FileMode }
	raw, err := base64.StdEncoding.DecodeString(resp.Header.Get("X-Docker-Container-Path-Stat"))
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, &stat); err != nil {
		return false, err
	}
	return stat.Mode.IsRegular() && stat.Mode.Perm()&0111 != 0, nil
}

func (d *DockerBackend) buildCreatePayload(req CreateRequest, consolePort string, hostPort int, applyBwrap bool) dockerCreatePayload {
	// Sort env keys for deterministic output
	keys := make([]string, 0, len(req.Env))
	for k := range req.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	envList := make([]string, 0, len(req.Env))
	for _, k := range keys {
		envList = append(envList, k+"="+req.Env[k])
	}

	p := dockerCreatePayload{
		Image:      req.Image,
		Env:        envList,
		WorkingDir: req.WorkingDir,
		Labels:     map[string]string{v1beta1.LabelRuntime: ResolveRuntime(req.Runtime, req.RuntimeFallback)},
	}

	if handoff := req.Labels[RuntimeHandoffLabel]; handoff != "" {
		p.Labels[RuntimeHandoffLabel] = handoff
		p.Labels[RuntimeHandoffSpecLabel] = req.Labels[RuntimeHandoffSpecLabel]
	}
	hc := &dockerHostConfig{
		NetworkMode: req.Network,
		ExtraHosts:  req.ExtraHosts,
	}
	runtime := ResolveRuntime(req.Runtime, req.RuntimeFallback)
	if runtime == RuntimeCodex || runtime == RuntimeChatGPT {
		// Codex's native bubblewrap sandbox needs unprivileged user namespaces;
		// Docker's default seccomp blocks them before any command can run.
		hc.SecurityOpt = []string{"seccomp=unconfined"}
	}
	if applyBwrap {
		hc.SecurityOpt = append(hc.SecurityOpt, "apparmor=agentteams-bwrap")
	}

	// Bind mounts
	for _, v := range req.Volumes {
		bind := v.HostPath + ":" + v.ContainerPath
		if v.ReadOnly {
			bind += ":ro"
		}
		hc.Binds = append(hc.Binds, bind)
	}

	// Restart policy
	if req.RestartPolicy != "" {
		hc.RestartPolicy = &dockerRestartPolicy{Name: req.RestartPolicy}
	}

	// Console port binding (CoPaw workers). Bound to loopback so the
	// automatically published console is not reachable from other hosts;
	// remote access can be granted via an explicit port mapping instead.
	if consolePort != "" && hostPort > 0 {
		portKey := consolePort + "/tcp"
		p.ExposedPorts = map[string]struct{}{portKey: {}}
		hc.PortBindings = map[string][]dockerPortBinding{
			portKey: {{HostIP: "127.0.0.1", HostPort: strconv.Itoa(hostPort)}},
		}
	}

	// Additional port mappings
	for _, pm := range req.Ports {
		proto := pm.Protocol
		if proto == "" {
			proto = "tcp"
		}
		portKey := pm.ContainerPort + "/" + proto
		if p.ExposedPorts == nil {
			p.ExposedPorts = make(map[string]struct{})
		}
		p.ExposedPorts[portKey] = struct{}{}
		if hc.PortBindings == nil {
			hc.PortBindings = make(map[string][]dockerPortBinding)
		}
		hc.PortBindings[portKey] = append(hc.PortBindings[portKey], dockerPortBinding{
			HostIP:   pm.HostIP,
			HostPort: pm.HostPort,
		})
	}

	if hc.NetworkMode != "" || len(hc.ExtraHosts) > 0 || len(hc.PortBindings) > 0 ||
		len(hc.Binds) > 0 || hc.RestartPolicy != nil || len(hc.SecurityOpt) > 0 {
		p.HostConfig = hc
	}

	// Network aliases
	if len(req.NetworkAliases) > 0 && req.Network != "" {
		p.NetworkingConfig = &dockerNetworkingConfig{
			EndpointsConfig: map[string]*dockerEndpointSettings{
				req.Network: {Aliases: req.NetworkAliases},
			},
		}
	}

	return p
}

func normalizeDockerStatus(status string) WorkerStatus {
	switch strings.ToLower(status) {
	case "running":
		return StatusRunning
	// A created container needs an explicit Start before token rotation can exec.
	case "created", "exited", "dead":
		return StatusStopped
	case "restarting":
		return StatusStarting
	default:
		return StatusUnknown
	}
}

// Derived from moby/profiles seccomp/default.json (Apache-2.0), revision
// 8c7b0d245fcc96dcb12ded02e1c2a976933cda90, with the final Bubblewrap
// setup rule added by the Harness coding-seccomp.sh. The runner applies
// a second filter before starting any project code.
//
//go:embed antigravity-seccomp.json
var antigravitySeccomp string
