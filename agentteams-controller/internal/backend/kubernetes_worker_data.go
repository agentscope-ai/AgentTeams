package backend

import (
	"context"
	"crypto/sha256"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const workerDataVolume = "agentteams-worker-data"

const workerDataLabel = "agentteams.io/worker-data"

var workerDataClaimPattern = regexp.MustCompile("^agentteams-data-[0-9a-f]{32}$")

func workerDataClaim(ref *metav1.OwnerReference) string {
	sum := sha256.Sum256([]byte(ref.UID))
	return fmt.Sprintf("agentteams-data-%x", sum[:16])
}

func validWorkerDataMount(p *corev1.Pod, m corev1.VolumeMount) bool {
	ref := metav1.GetControllerOf(p)
	if ref == nil || ref.Kind != "Worker" || ref.UID == "" || m.MountPath != workerDataPath || m.SubPath != "" || m.SubPathExpr != "" || m.ReadOnly || m.MountPropagation != nil {
		return false
	}
	for _, v := range p.Spec.Volumes {
		if v.Name == workerDataVolume && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == workerDataClaim(ref) && !v.PersistentVolumeClaim.ReadOnly {
			return true
		}
	}
	return false
}

// The account supervisor drops supplementary groups. Initialise only the private
// data disk, without changing fsGroup or exposing the login or token volumes.
func workerDataInit(image string, mount corev1.VolumeMount, uid int) corev1.Container {
	root := int64(0)
	no, yes := false, true
	return corev1.Container{Name: "init-worker-data", Image: image, ImagePullPolicy: corev1.PullIfNotPresent,
		SecurityContext: &corev1.SecurityContext{RunAsUser: &root, RunAsNonRoot: &no, AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes},
		Command: []string{"/bin/sh", "-ec", fmt.Sprintf(`cd %s
for dir in %s; do
  test ! -L "$dir"
  mkdir -p "$dir"
  chown %d:%d "$dir"
  chmod 0750 "$dir"
done`, workerDataPath, strings.Join(workerDataDirs[:], " "), uid, uid)}, VolumeMounts: []corev1.VolumeMount{mount}}
}

func (k *K8sBackend) attachWorkerData(ctx context.Context, p *corev1.Pod, req CreateRequest) error {
	for _, v := range p.Spec.Volumes {
		if v.PersistentVolumeClaim != nil && workerDataClaimPattern.MatchString(v.PersistentVolumeClaim.ClaimName) {
			return fmt.Errorf("worker data claims are controller-managed")
		}
	}
	sc := k.config.WorkerDataStorageClass
	w, ok := req.Owner.(*v1beta1.Worker)
	if sc == "" || !ok || w == nil || !SupportsWorkerDataVolume(req.Runtime) || req.DeployMode == v1beta1.DeployModeRemote || req.WorkersDeps != nil {
		return nil
	}
	ref := metav1.GetControllerOf(p)
	c := accountContainer(p)
	if ref == nil || ref.Kind != "Worker" || ref.UID == "" || ref.UID != w.UID || w.DeletionTimestamp != nil || w.Namespace != p.Namespace || p.Namespace != k.namespace || c == nil || k.accounts == nil {
		return fmt.Errorf("worker data requires a local Worker identity and PVC client")
	}
	size, err := resource.ParseQuantity(k.config.WorkerDataSize)
	if err != nil || size.Sign() <= 0 || k.config.WorkerDataInitImage == "" {
		return fmt.Errorf("worker data requires a positive size and trusted AGENTTEAMS_K8S_WORKER_DATA_INIT_IMAGE")
	}
	for _, v := range p.Spec.Volumes {
		if v.Name == workerDataVolume {
			return fmt.Errorf("worker data volume name already in use")
		}
	}
	for _, container := range slices.Concat(p.Spec.Containers, p.Spec.InitContainers) {
		for _, device := range container.VolumeDevices {
			if device.Name == workerDataVolume {
				return fmt.Errorf("worker data volume cannot be a raw device")
			}
		}
		if container.Name == "init-worker-data" {
			return fmt.Errorf("worker data init container name already in use")
		}
		for _, m := range container.VolumeMounts {
			target := path.Clean(m.MountPath)
			if m.Name == workerDataVolume || container.Name == c.Name && (target == "/" || target == "/opt" || target == workerDataPath || strings.HasPrefix(target, workerDataPath+"/")) {
				return fmt.Errorf("worker data mount conflicts with template")
			}
		}
	}
	name := workerDataClaim(ref)
	claims := k.accounts.PersistentVolumeClaims(p.Namespace)
	claim, err := claims.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		claim, err = claims.Create(ctx, &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: p.Namespace, Labels: map[string]string{workerDataLabel: "true"}, OwnerReferences: []metav1.OwnerReference{*ref}},
			Spec: corev1.PersistentVolumeClaimSpec{AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, StorageClassName: &sc,
				Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}}}}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			claim, err = claims.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return fmt.Errorf("provision worker data: %w", err)
	}
	owner := metav1.GetControllerOf(claim)
	spec := claim.Spec
	if claim.UID == "" || claim.DeletionTimestamp != nil || claim.Labels[workerDataLabel] != "true" ||
		owner == nil || owner.UID != ref.UID || owner.Name != ref.Name || owner.Kind != ref.Kind || owner.APIVersion != ref.APIVersion ||
		spec.StorageClassName == nil || *spec.StorageClassName != sc ||
		len(spec.AccessModes) != 1 || spec.AccessModes[0] != corev1.ReadWriteOnce ||
		(spec.VolumeMode != nil && *spec.VolumeMode != corev1.PersistentVolumeFilesystem) ||
		spec.DataSource != nil || spec.DataSourceRef != nil || spec.Resources.Requests.Storage().Cmp(size) < 0 {
		return fmt.Errorf("worker data claim %s ownership or storage mismatch", name)
	}
	mount := corev1.VolumeMount{Name: workerDataVolume, MountPath: workerDataPath}
	p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: workerDataVolume, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}}})
	p.Spec.InitContainers = append(p.Spec.InitContainers, workerDataInit(k.config.WorkerDataInitImage, mount, workerDataUID(req.Runtime)))
	c.VolumeMounts = append(c.VolumeMounts, mount)
	existing := make(map[string]string)
	for _, entry := range c.Env {
		existing[entry.Name] = entry.Value
	}
	c.Env = append(c.Env, buildK8sEnvVars(workerCacheEnv(existing))...)
	return nil
}
