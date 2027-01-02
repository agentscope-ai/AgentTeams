package backend

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/pkg/envproxy"
)

const (
	envProxyBinary  = "/usr/local/bin/agentteams-envproxy"
	envProxyLabel   = "agentteams.io/envproxy-id"
	envProxyPolicy  = "agentteams.io/envproxy-approval"
	envProxyOwner   = "agentteams.io/envproxy-for"
	envProxyBundle  = "/etc/agentteams-envproxy.pem"
	envProxyBash    = "/etc/agentteams-envproxy.bash"
	envProxyHandles = "/etc/agentteams-envproxy-handles.json"
)

func envProxyName(container string) string {
	return fmt.Sprintf("agentteams-envproxy-%.32x", sha256.Sum256([]byte(container)))
}

var immutableImage = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// Only an operator can select a standalone image. A Worker-supplied image
// must never receive the signing root or the replacement table.
func (d *DockerBackend) envProxyImage(ctx context.Context) (string, error) {
	if id := d.config.EnvProxyImageID; id != "" {
		if !immutableImage.MatchString(id) {
			return "", errors.New("expected an immutable local envproxy image ID")
		}
		return id, nil
	}
	host, err := os.Hostname()
	if err != nil {
		return "", err
	}
	self, err := d.WithPrefix("").Status(ctx, host)
	if err != nil || self.ImageID == "" {
		return "", errors.New("cannot resolve embedded Controller image for HTTPS environment")
	}
	return self.ImageID, nil
}

func (d *DockerBackend) prepareEnvProxy(ctx context.Context, container string, req *CreateRequest, projectOnly bool) (*envproxy.Config, error) {
	if len(req.PrivateEnv) == 0 {
		return nil, nil
	}
	switch req.Network {
	case "", "none", "bridge", "host", "default":
		return nil, errors.New("private environment requires a dedicated Docker network")
	}
	if strings.HasPrefix(req.Network, "container:") {
		return nil, errors.New("cannot share another container's network for private environment")
	}
	config, err := projectPrivateEnv(req, projectOnly)
	if err != nil {
		return nil, err
	}
	endpoint := d.config.EnvApprovalURL
	if endpoint == "" {
		host, err := os.Hostname()
		if err != nil {
			return nil, err
		}
		self, err := d.WithPrefix("").inspectContainer(ctx, host)
		if err != nil || self.dockerName == "" {
			return nil, errors.New("cannot resolve approval endpoint")
		}
		endpoint = "http://" + self.dockerName + ":8090"
	}
	config.Authority.Endpoint = endpoint
	// Retire an old network owner before taking the name. Handoffs must
	// never displace an existing instance.
	old, err := d.WithPrefix("").Status(ctx, envProxyName(container))
	if err != nil {
		return nil, err
	}
	if old.Status != StatusNotFound {
		if old.envProxyOwner != container || req.Labels[RuntimeHandoffLabel] != "" {
			return nil, fmt.Errorf("%w: HTTPS environment already exists", ErrConflict)
		}
		// Only reclaim an orphan. A live pair may belong to a concurrent
		// create, and the reconciler already handles intentional replacement.
		worker, err := d.WithPrefix("").Status(ctx, container)
		if err != nil {
			return nil, err
		}
		if worker.Status != StatusNotFound {
			return nil, fmt.Errorf("%w: Worker already exists", ErrConflict)
		}
		if err := d.removeEnvProxy(ctx, container, old.ContainerID); err != nil {
			return nil, err
		}
	}
	return config, nil
}

// Transfer the network (including the original DNS aliases and published
// ports), but no mounts, runtime credentials, PID namespace or Docker socket.
func (d *DockerBackend) startEnvProxy(ctx context.Context, name string, worker *dockerCreatePayload, config *envproxy.Config) (string, error) {
	image, err := d.envProxyImage(ctx)
	if err != nil {
		return "", err
	}
	net := worker.HostConfig
	aliases := []string{name}
	if worker.NetworkingConfig != nil {
		aliases = append(aliases, worker.NetworkingConfig.EndpointsConfig[net.NetworkMode].Aliases...)
	}
	sidecar := dockerCreatePayload{
		Image:        image,
		Entrypoint:   []string{envProxyBinary, "init"},
		Healthcheck:  &dockerHealthcheck{Test: []string{"NONE"}},
		Labels:       map[string]string{envProxyOwner: name},
		ExposedPorts: worker.ExposedPorts,
		HostConfig: &dockerHostConfig{
			NetworkMode: net.NetworkMode, ExtraHosts: net.ExtraHosts, PortBindings: net.PortBindings,
			CapAdd:        []string{"NET_ADMIN"},
			SecurityOpt:   []string{"no-new-privileges"},
			RestartPolicy: &dockerRestartPolicy{Name: "unless-stopped"},
		},
		NetworkingConfig: &dockerNetworkingConfig{EndpointsConfig: map[string]*dockerEndpointSettings{
			net.NetworkMode: {Aliases: aliases},
		}},
	}
	if config.ProjectListener {
		// The Harness connects through its private relay. No packet
		// redirection, extra capabilities or changes to native login TLS.
		sidecar.User = "65532:65532"
		sidecar.Entrypoint = []string{envProxyBinary, "serve-project"}
		sidecar.HostConfig.CapAdd = nil
		sidecar.HostConfig.CapDrop = []string{"ALL"}
	}
	body, err := json.Marshal(sidecar)
	if err != nil {
		return "", err
	}
	id, err := d.doCreate(ctx, envProxyName(name), body, false)
	if err != nil {
		return "", err
	}
	proof, err := json.Marshal(config.Authority)
	if err != nil || d.writeContainerFileWithMode(ctx, id, "/env-authority.json", string(proof), 0400, 0, 0) != nil {
		return id, errors.New("cannot provision approval identity")
	}
	data, err := json.Marshal(config)
	if err != nil || d.writeContainerFileWithMode(ctx, id, "/envproxy.json", string(data), 0400, 65532, 65532) != nil {
		return id, errors.New("cannot project HTTPS credentials")
	}
	if err := d.startContainer(ctx, id); err != nil {
		return id, err
	}
	deadline, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for d.execContainer(deadline, id, "65532", []string{envProxyBinary, "check-approval-v1"}) != nil {
		select {
		case <-deadline.Done():
			return id, errors.New("HTTPS environment did not become ready")
		case <-time.After(100 * time.Millisecond):
		}
	}
	worker.Labels[envProxyLabel] = id
	worker.Labels[envProxyPolicy] = "v1"
	worker.NetworkingConfig, worker.ExposedPorts = nil, nil
	net.NetworkMode, net.ExtraHosts, net.PortBindings = "container:"+id, nil, nil
	net.CapDrop = []string{"NET_RAW", "NET_ADMIN"}
	return id, nil
}

var shellVariable = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// DeepSeek scrubs KEY, TOKEN, SECRET and PASSWORD from child environments.
// Its Bash startup file can only contain freshly generated opaque handles.
func bashProjection(req CreateRequest, config *envproxy.Config) (string, error) {
	var file strings.Builder
	for key := range req.PrivateEnv {
		token := req.Env[key]
		if _, ok := config.Replacements[token]; !ok {
			continue
		}
		if !shellVariable.MatchString(key) || !shellVariable.MatchString(token) {
			return "", errors.New("invalid projected variable")
		}
		fmt.Fprintf(&file, "if [[ ! -v %s ]]; then export %s='%s'; fi\n", key, key, token)
	}
	return file.String(), nil
}

func (d *DockerBackend) installEnvTrust(ctx context.Context, id string, req CreateRequest, config *envproxy.Config) error {
	if config.ProjectListener {
		// Native tools with clearenv receive only generated handles. Never
		// serialize PrivateEnv or include a platform or account credential.
		if err := d.writeContainerFileWithMode(ctx, id, envProxyHandles, config.ProjectHandles, 0400, 0, 0); err != nil {
			return err
		}
	}
	if req.Env["BASH_ENV"] == envProxyBash {
		script, err := bashProjection(req, config)
		if err != nil {
			return err
		}
		if err := d.writeContainerFileWithMode(ctx, id, envProxyBash, script, 0444, 0, 0); err != nil {
			return err
		}
	}
	endpoint := "http://localhost/containers/" + url.PathEscape(id)
	roots, err := d.readContainerFile(ctx, endpoint, "/etc/ssl/certs/ca-certificates.crt")
	if err != nil {
		return fmt.Errorf("read Worker trust store: %w", err)
	}
	return d.writeContainerFileWithMode(ctx, id, envProxyBundle, roots+"\n"+string(config.Certificate), 0444, 0, 0)
}

func publicHandles(req CreateRequest, config *envproxy.Config) (string, error) {
	handles := make(map[string]string, len(req.PrivateEnv))
	for k := range req.PrivateEnv {
		v := req.Env[k]
		if !shellVariable.MatchString(k) {
			return "", errors.New("invalid projected name")
		}
		if _, ok := config.Replacements[v]; !ok {
			u, err := url.Parse(v)
			if err != nil || u.Scheme != "https" || config.Hosts[u.Host] == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				return "", errors.New("unrecognized private environment projection")
			}
		}
		handles[k] = v
	}
	data, err := json.Marshal(handles)
	if err != nil || len(data) > 256<<10 {
		return "", errors.New("invalid environment projection size")
	}
	return string(data), nil
}

func (d *DockerBackend) removeEnvProxy(ctx context.Context, name, expectedID string) error {
	current, err := d.WithPrefix("").inspectContainer(ctx, envProxyName(name))
	if err != nil {
		return err
	}
	if current.Status == StatusNotFound || current.envProxyOwner != name || current.ContainerID == "" ||
		(expectedID != "" && current.ContainerID != expectedID) {
		return nil
	}
	code, err := d.dockerInstanceRequest(ctx, http.MethodDelete, current.ContainerID, "?force=true&v=true")
	if err != nil {
		return err
	}
	if code != http.StatusNoContent && code != http.StatusNotFound {
		return fmt.Errorf("remove HTTPS environment: HTTP %d", code)
	}
	return nil
}

// Fetch only the current sidecar's approval identity via the Docker socket.
// No bearer token is accepted from the Worker or exposed through Docker labels.
func (d *DockerBackend) EnvAuthority(ctx context.Context, worker string) (envproxy.Authority, error) {
	var a envproxy.Authority
	current, err := d.Status(ctx, worker)
	if err != nil || current.EnvProxyID == "" || current.Status != StatusRunning {
		return a, errors.New("no active credential proxy")
	}
	raw, err := d.readContainerFile(ctx, "http://localhost/containers/"+url.PathEscape(current.EnvProxyID), "/env-authority.json")
	if err != nil || json.Unmarshal([]byte(raw), &a) != nil || a.Worker != worker {
		return envproxy.Authority{}, errors.New("invalid approval identity")
	}
	return a, nil
}

// Shared by the Docker network owner and the Kubernetes Pod sidecar.
func projectPrivateEnv(req *CreateRequest, projectOnly bool) (*envproxy.Config, error) {
	env, config, err := envproxy.Project(req.PrivateEnv)
	if err != nil {
		return nil, err
	}
	if projectOnly {
		// An isolated tool mounts its handles on demand. No projection
		// into the login, model, or other Worker service environments.
		config.ProjectListener = true
		handles, err := publicHandles(CreateRequest{PrivateEnv: req.PrivateEnv, Env: env}, config)
		if err != nil {
			return nil, err
		}
		config.ProjectHandles = handles
	} else {
		if req.Runtime == RuntimeDeepSeekHarness || req.Runtime == RuntimeDSHChatGPT {
			env["BASH_ENV"] = envProxyBash
		}
		for _, k := range []string{"SSL_CERT_FILE", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO", "NODE_EXTRA_CA_CERTS"} {
			if _, exists := env[k]; exists {
				return nil, fmt.Errorf("reserved private environment variable %s", k)
			}
			env[k] = envProxyBundle
		}
		if req.Env == nil {
			req.Env = map[string]string{}
		}
		for k, v := range env {
			if _, exists := req.Env[k]; exists {
				return nil, fmt.Errorf("private environment conflicts with existing variable %s", k)
			}
			req.Env[k] = v
		}
		for alias := range config.Hosts {
			req.ExtraHosts = append(req.ExtraHosts, alias+":127.0.0.1")
		}
	}
	w, ok := req.Owner.(*v1.Worker)
	if !ok || w == nil || w.Name != req.Name || w.UID == "" || w.Spec.SecureEnvRevision == "" {
		return nil, errors.New("missing credential owner")
	}
	config.Authority = envproxy.Authority{Identity: envproxy.Identity{Worker: w.Name, UID: string(w.UID), Revision: w.Spec.SecureEnvRevision}, Key: rand.Text() + rand.Text()}
	return config, nil
}
