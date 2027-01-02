package backend

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/secureenv"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/pkg/envproxy"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const (
	envSidecar     = "agentteams-envproxy"
	envNetworkInit = "agentteams-envproxy-net"
	envPublic      = "agentteams-envproxy-public"
	envPrivate     = "agentteams-envproxy-private"
	envSession     = "agentteams-envproxy-session"
)

var errEnvSession = errors.New("credential proxy session unavailable")

func (k *K8sBackend) attachEnvProxy(pod *corev1.Pod, req CreateRequest, c *envproxy.Config) (*corev1.Secret, error) {
	s := &pod.Spec
	if s.HostNetwork || s.HostPID || ptr.Deref(s.ShareProcessNamespace, false) {
		return nil, errors.New("credential isolation requires private Pod network and process namespaces")
	}
	for _, v := range s.Volumes {
		if v.HostPath != nil || v.Name == envPublic || v.Name == envPrivate || v.Name == envSession {
			return nil, errors.New("incompatible credential Pod volume")
		}
	}
	for _, group := range [][]corev1.Container{s.InitContainers, s.Containers} {
		for i := range group {
			ctr := &group[i]
			if ctr.Name == envSidecar || ctr.Name == envNetworkInit {
				return nil, errors.New("reserved credential container name")
			}
			for _, m := range ctr.VolumeMounts {
				if m.Name == envPrivate || m.Name == envSession || m.Name == envPublic {
					return nil, errors.New("reserved credential volume mount")
				}
			}
			if ctr.SecurityContext == nil {
				ctr.SecurityContext = &corev1.SecurityContext{}
			}
			sc := ctr.SecurityContext
			if ptr.Deref(sc.Privileged, false) {
				return nil, errors.New("privileged Pod container incompatible with credential isolation")
			}
			if sc.Capabilities == nil {
				sc.Capabilities = &corev1.Capabilities{}
			}
			for _, capability := range []corev1.Capability{"NET_ADMIN", "NET_RAW", "SYS_ADMIN", "SYS_PTRACE"} {
				if slices.Contains(sc.Capabilities.Add, capability) || slices.Contains(sc.Capabilities.Add, "ALL") {
					return nil, errors.New("unsafe Pod capabilities for credential isolation")
				}
				if !slices.Contains(sc.Capabilities.Drop, "ALL") && !slices.Contains(sc.Capabilities.Drop, capability) {
					sc.Capabilities.Drop = append(sc.Capabilities.Drop, capability)
				}
			}
		}
	}
	// Project only public files into the Worker. Its volume cannot address
	// envproxy.json, the signing key or the original secure-input Secret.
	var id [16]byte
	rand.Read(id[:])
	name := fmt.Sprintf("at-env-%x", id[:])
	data := map[string][]byte{}
	public := corev1.SecretVolumeSource{SecretName: name, DefaultMode: ptr.To(int32(0444))}
	worker := accountContainer(pod)
	mount := func(key, path string, b []byte) {
		data[key] = b
		public.Items = append(public.Items, corev1.KeyToPath{Key: key, Path: key})
		worker.VolumeMounts = append(worker.VolumeMounts, corev1.VolumeMount{Name: envPublic, MountPath: path, SubPath: key, ReadOnly: true})
	}
	roots, err := os.ReadFile("/etc/ssl/cert.pem")
	if err != nil {
		roots, err = os.ReadFile("/etc/ssl/certs/ca-certificates.crt")
	}
	if err != nil {
		return nil, errors.New("cannot read Controller CA bundle")
	}
	mount("ca.pem", envProxyBundle, append(append(roots, '\n'), c.Certificate...))
	if c.ProjectListener {
		mount("handles.json", envProxyHandles, []byte(c.ProjectHandles))
	}
	if req.Env["BASH_ENV"] == envProxyBash {
		script, err := bashProjection(req, c)
		if err != nil {
			return nil, err
		}
		mount("bash", envProxyBash, []byte(script))
	}
	session := *c
	session.Hosts, session.Replacements = nil, nil
	data["envproxy.json"], err = json.Marshal(session)
	if err != nil {
		return nil, err
	}
	s.Volumes = append(s.Volumes,
		corev1.Volume{Name: envPublic, VolumeSource: corev1.VolumeSource{Secret: &public}},
		corev1.Volume{Name: envSession, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name, Items: []corev1.KeyToPath{{Key: "envproxy.json", Path: "envproxy.json"}}, DefaultMode: ptr.To(int32(0444))}}},
		corev1.Volume{Name: envPrivate, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: secureenv.Name(c.Authority.Revision), DefaultMode: ptr.To(int32(0444))}}})
	if !c.ProjectListener {
		s.InitContainers = append(s.InitContainers, envNetInit(k.config.EnvProxyImage))
	}
	probe := func() *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{envProxyBinary, "check-approval-v1"}}}, PeriodSeconds: 3, TimeoutSeconds: 2, FailureThreshold: 10}
	}
	s.InitContainers = append(s.InitContainers, corev1.Container{
		Name: envSidecar, Image: k.config.EnvProxyImage, Command: []string{envProxyBinary, "serve-mounted"},
		RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways), StartupProbe: probe(), ReadinessProbe: probe(),
		SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(65532)), RunAsGroup: ptr.To(int64(65532)), RunAsNonRoot: ptr.To(true), ReadOnlyRootFilesystem: ptr.To(true), AllowPrivilegeEscalation: ptr.To(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
		VolumeMounts:    []corev1.VolumeMount{{Name: envSession, MountPath: "/envproxy.json", SubPath: "envproxy.json", ReadOnly: true}, {Name: envPrivate, MountPath: "/var/run/agentteams-private", ReadOnly: true}},
	})
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: pod.Namespace}, Type: corev1.SecretTypeOpaque, Immutable: ptr.To(true), Data: data}, nil
}

func envNetInit(image string) corev1.Container {
	return corev1.Container{Name: envNetworkInit, Image: image, Command: []string{envProxyBinary, "net-init"},
		SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsNonRoot: ptr.To(false), AllowPrivilegeEscalation: ptr.To(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"NET_ADMIN", "NET_RAW"}}}}
}

// A non-optional Secret gates startup. Publish it only for the UID returned
// by admission. Pod deletion garbage-collects this session, not the source.
func (k *K8sBackend) publishEnvProxy(ctx context.Context, pod *corev1.Pod, session *corev1.Secret) error {
	if pod.UID == "" || podEnvProxyID(pod) != session.Name {
		return errEnvSession
	}
	session.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID, Controller: ptr.To(true)}}
	if _, err := k.secrets.Secrets(pod.Namespace).Create(ctx, session, metav1.CreateOptions{}); err != nil {
		return errEnvSession
	}
	return nil
}

func podEnvProxyID(p *corev1.Pod) string {
	for _, c := range p.Spec.InitContainers {
		if c.Name == envSidecar && ptr.Deref(c.RestartPolicy, "") == corev1.ContainerRestartPolicyAlways {
			for _, v := range p.Spec.Volumes {
				if v.Name == envSession && v.Secret != nil && strings.HasPrefix(v.Secret.SecretName, "at-env-") {
					return v.Secret.SecretName
				}
			}
		}
	}
	return ""
}

func (k *K8sBackend) EnvAuthority(ctx context.Context, worker string) (envproxy.Authority, error) {
	var zero envproxy.Authority
	if k.secrets == nil {
		return zero, errEnvSession
	}
	p, err := k.client.Pods(k.namespace).Get(ctx, k.workerPodName(worker), metav1.GetOptions{})
	if err != nil || p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning || podEnvProxyID(p) == "" {
		return zero, errEnvSession
	}
	w := metav1.GetControllerOf(p)
	if w == nil || w.Kind != "Worker" || w.Name != worker {
		return zero, errEnvSession
	}
	s, err := k.secrets.Secrets(k.namespace).Get(ctx, podEnvProxyID(p), metav1.GetOptions{})
	if err != nil || !ptr.Deref(s.Immutable, false) || !metav1.IsControlledBy(s, p) {
		return zero, errEnvSession
	}
	var config envproxy.Config
	if json.Unmarshal(s.Data["envproxy.json"], &config) != nil || config.Authority.Worker != worker || config.Authority.UID != string(w.UID) {
		return zero, errEnvSession
	}
	return config.Authority, nil
}

// Subscription login checks the admitted Pod again. Permit only the exact
// controller-added network initializer and the public file subpaths; never
// relax the account PVC or SA token isolation checks for other containers.
func (k *K8sBackend) isolatedLoginPod(p *corev1.Pod, profile string) bool {
	id := podEnvProxyID(p)
	if id == "" {
		return isolatedAccountPod(p, profile, true)
	}
	if k.config.EnvProxyImage == "" {
		return false
	}
	cp := p.DeepCopy()
	worker := accountContainer(cp)
	if worker == nil {
		return false
	}
	keys := map[string]string{"ca.pem": envProxyBundle, "bash": envProxyBash, "handles.json": envProxyHandles}
	public := map[string]bool{}
	for _, v := range cp.Spec.Volumes {
		if v.Name != envPublic {
			continue
		}
		if v.Secret == nil || v.Secret.SecretName != id {
			return false
		}
		for _, item := range v.Secret.Items {
			if keys[item.Key] == "" || item.Path != item.Key {
				return false
			}
			public[item.Key] = true
		}
	}
	if !public["ca.pem"] {
		return false
	}
	for _, m := range worker.VolumeMounts {
		if m.Name == envPublic && (!m.ReadOnly || !public[m.SubPath] || m.SubPathExpr != "" || m.MountPath != keys[m.SubPath] || m.MountPropagation != nil) {
			return false
		}
	}
	worker.VolumeMounts = slices.DeleteFunc(worker.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == envPublic })
	for _, c := range cp.Spec.InitContainers {
		if c.Name == envSidecar && (c.Image != k.config.EnvProxyImage || !slices.Equal(c.Command, []string{envProxyBinary, "serve-mounted"})) {
			return false
		}
		if c.Name == envNetworkInit {
			expected := envNetInit(k.config.EnvProxyImage)
			if c.Image != expected.Image || !slices.Equal(c.Command, expected.Command) || len(c.Args)+len(c.Env)+len(c.EnvFrom)+len(c.VolumeMounts)+len(c.VolumeDevices) != 0 || c.Lifecycle != nil || !reflect.DeepEqual(c.SecurityContext, expected.SecurityContext) {
				return false
			}
		}
	}
	cp.Spec.InitContainers = slices.DeleteFunc(cp.Spec.InitContainers, func(c corev1.Container) bool { return c.Name == envNetworkInit })
	return isolatedAccountPod(cp, profile, true)
}
