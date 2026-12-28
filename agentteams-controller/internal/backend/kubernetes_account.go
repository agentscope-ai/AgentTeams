package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

const (
	accountMount       = "/var/lib/codex-chatgpt"
	accountVolume      = "codex-account"
	claimUIDAnnotation = "agentteams.io/codex-claim-uid"
)

var errAccountUnavailable = errors.New("native authorization unavailable")

// Keep exec private to the account adapter. It never accepts a shell command,
// OAuth redirect, credentials or stdin from a client.
type codexAccountClient interface {
	PersistentVolumeClaims(string) coreclient.PersistentVolumeClaimInterface
	accountAction(context.Context, *corev1.Pod, string, string) ([]byte, error)
}
type podAccountClient struct {
	*coreclient.CoreV1Client
	config *rest.Config
}

func (k *K8sBackend) validateCodexImage(image string) error {
	if k.config.CodexAccountImage == "" || k.config.CodexAccountStorageClass == "" {
		return errors.New("Kubernetes Codex subscription requires an operator-configured account image and storage class")
	}
	if image != "" && image != k.config.CodexAccountImage {
		return errors.New("native account requires the operator-configured harness image")
	}
	if size, err := resource.ParseQuantity(k.config.CodexAccountSize); err != nil || size.Sign() <= 0 {
		return errors.New("invalid Codex account volume size")
	}
	return nil
}

func (k *K8sBackend) prepareCodexWorker(req *CreateRequest) error {
	if err := k.validateCodexImage(req.Image); err != nil {
		return err
	}
	w, ok := req.Owner.(*v1beta1.Worker)
	if !ok || w == nil || w.UID == "" || w.Name == "" || w.Name != req.Name || w.Namespace != k.namespace || w.DeletionTimestamp != nil || w.Spec.DeploymentRuntime() != RuntimeChatGPT ||
		w.Labels[v1beta1.LabelController] != k.config.ControllerName || k.config.ControllerName == "" {
		return errors.New("Codex account requires a local Worker owned by this controller")
	}
	if (w.Spec.Image != "" && w.Spec.Image != k.config.CodexAccountImage) || req.ContainerName != "" || req.NamePrefix != "" || req.WorkersDeps != nil || len(req.Volumes) > 0 ||
		(req.ServiceAccountName != "" && req.ServiceAccountName != k.workerNamePrefix()+req.Name) || req.Env["AGENTTEAMS_AGENT_ROLE"] == "manager" {
		return errors.New("unexpected Codex Worker launch override")
	}
	req.Image = k.config.CodexAccountImage
	return nil
}

func (k *K8sBackend) attachCodexAccount(ctx context.Context, pod *corev1.Pod, profile string) error {
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && strings.HasPrefix(v.PersistentVolumeClaim.ClaimName, "agentteams-native-") {
			return errors.New("reserved native account volume")
		}
	}
	if profile != RuntimeChatGPT {
		return nil
	}
	ref := metav1.GetControllerOf(pod)
	if ref == nil || k.accounts == nil || !isolatedAccountPod(pod) {
		return errors.New("Codex subscription requires an isolated Worker Pod")
	}
	pod.Spec.EnableServiceLinks = new(bool)
	pod.Labels[v1beta1.LabelRuntime] = RuntimeChatGPT
	pod.Labels[v1beta1.LabelWorker] = ref.Name
	pod.Labels[v1beta1.LabelController] = k.config.ControllerName
	name := nativeVolume(profile, string(ref.UID))
	claims := k.accounts.PersistentVolumeClaims(pod.Namespace)
	claim, err := claims.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		sc := k.config.CodexAccountStorageClass
		claim, err = claims.Create(ctx, &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: pod.Namespace, OwnerReferences: []metav1.OwnerReference{*ref}},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				StorageClassName: &sc,
				Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(k.config.CodexAccountSize)}},
			},
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			claim, err = claims.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return fmt.Errorf("provision Codex account claim: %w", err)
	}
	if !k.ownedClaim(claim, ref) {
		return errors.New("Codex account claim ownership or storage mismatch")
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[claimUIDAnnotation] = string(claim.UID)
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: accountVolume, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}}})
	c := &pod.Spec.Containers[0]
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: accountVolume, MountPath: accountMount})
	c.Env = append(c.Env, corev1.EnvVar{Name: "AGENTTEAMS_ACCOUNT_POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}})
	return nil
}

func isolatedAccountPod(p *corev1.Pod) bool {
	s := p.Spec
	if len(s.Containers) != 1 || len(s.InitContainers) != 0 || len(s.EphemeralContainers) != 0 || s.HostPID || s.HostIPC || s.HostNetwork || (s.ShareProcessNamespace != nil && *s.ShareProcessNamespace) {
		return false
	}
	c := s.Containers[0]
	if c.Name != "worker" || len(c.Command)+len(c.Args)+len(c.EnvFrom) != 0 || c.Lifecycle != nil || c.LivenessProbe != nil || c.ReadinessProbe != nil || c.StartupProbe != nil || len(c.VolumeDevices) > 0 || (c.SecurityContext != nil && c.SecurityContext.Privileged != nil && *c.SecurityContext.Privileged) {
		return false
	}
	for _, m := range c.VolumeMounts {
		if m.Name == "agentteams-token" && m.MountPath == "/var/run/secrets/agentteams" && m.ReadOnly {
			continue
		}
		if m.Name == accountVolume && m.MountPath == accountMount && m.SubPath == "" && m.SubPathExpr == "" && !m.ReadOnly {
			continue
		}
		return false
	}
	return true
}

func (k *K8sBackend) ownedClaim(c *corev1.PersistentVolumeClaim, ref *metav1.OwnerReference) bool {
	owner := metav1.GetControllerOf(c)
	return c.UID != "" && c.DeletionTimestamp == nil && owner != nil && owner.UID == ref.UID && owner.Kind == "Worker" && owner.Name == ref.Name && owner.APIVersion == ref.APIVersion &&
		c.Spec.StorageClassName != nil && *c.Spec.StorageClassName == k.config.CodexAccountStorageClass &&
		len(c.Spec.AccessModes) == 1 && c.Spec.AccessModes[0] == corev1.ReadWriteOnce && c.Spec.DataSource == nil && c.Spec.DataSourceRef == nil
}

// Re-read the Pod and its PVC on every operation, including status and logout.
// A same-name replacement is not the same account.
func (k *K8sBackend) ChatGPTLogin(ctx context.Context, name, uid, action, ticket, code string) (LoginResult, error) {
	if code != "" || !ticketID.MatchString(ticket) || uid == "" || k.accounts == nil || k.validateCodexImage("") != nil {
		return LoginResult{}, errAccountUnavailable
	}
	switch action {
	case "start", "status", "cancel", "logout", "models":
	default:
		return LoginResult{}, errAccountUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	pods := k.client.Pods(k.namespace)
	p, err := pods.Get(ctx, k.workerPodName(name), metav1.GetOptions{})
	if err != nil || p.UID == "" || p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning || !isolatedAccountPod(p) ||
		p.Labels[v1beta1.LabelController] != k.config.ControllerName || p.Labels[v1beta1.LabelRuntime] != RuntimeChatGPT || p.Labels[v1beta1.LabelWorker] != name ||
		p.Spec.ServiceAccountName != k.workerNamePrefix()+name || p.Spec.Containers[0].Image != k.config.CodexAccountImage {
		return LoginResult{}, errAccountUnavailable
	}
	ref := metav1.GetControllerOf(p)
	if ref == nil || ref.APIVersion != v1beta1.SchemeGroupVersion.String() || ref.Name != name || ref.Kind != "Worker" || string(ref.UID) != uid {
		return LoginResult{}, errAccountUnavailable
	}
	claimName := nativeVolume(RuntimeChatGPT, uid)
	mounted, matched := false, false
	for _, m := range p.Spec.Containers[0].VolumeMounts {
		if m.Name == accountVolume {
			mounted = true
		}
	}
	for _, v := range p.Spec.Volumes {
		if v.Name == accountVolume && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claimName {
			matched = true
		}
	}
	if !mounted || !matched {
		return LoginResult{}, errAccountUnavailable
	}
	claim, err := k.accounts.PersistentVolumeClaims(k.namespace).Get(ctx, claimName, metav1.GetOptions{})
	if err != nil || !k.ownedClaim(claim, ref) || string(claim.UID) != p.Annotations[claimUIDAnnotation] {
		return LoginResult{}, errAccountUnavailable
	}
	out, err := k.accounts.accountAction(ctx, p, action, ticket)
	var result LoginResult
	if err != nil || json.Unmarshal(out, &result) != nil {
		return LoginResult{}, errAccountUnavailable
	}
	current, err := pods.Get(ctx, p.Name, metav1.GetOptions{})
	if err != nil || current.UID != p.UID || current.DeletionTimestamp != nil {
		return LoginResult{}, errAccountUnavailable
	}
	return codexLoginResult(action, result)
}

// pods/exec addresses a name. Check the downward API UID inside the container
// before dispatch so a replacement cannot receive a stale logout or login.
func (c *podAccountClient) accountAction(ctx context.Context, p *corev1.Pod, action, ticket string) ([]byte, error) {
	cmd := []string{"/bin/sh", "-c", `[ "$AGENTTEAMS_ACCOUNT_POD_UID" = "$1" ] && exec /opt/venv/bin/python -I /opt/at/account.py "$2" "$3"`, "codex-account", string(p.UID), action, ticket}
	url := c.RESTClient().Post().Namespace(p.Namespace).Resource("pods").Name(p.Name).SubResource("exec").VersionedParams(&corev1.PodExecOptions{Container: "worker", Command: cmd, Stdout: true}, scheme.ParameterCodec).URL()
	exec, err := remotecommand.NewSPDYExecutor(c.config, "POST", url)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &out})
	return out.Bytes(), err
}
