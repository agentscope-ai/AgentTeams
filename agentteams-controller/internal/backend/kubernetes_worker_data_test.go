package backend

import (
	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
)

func TestWorkerDataFollowsWorkerNotAccountOrHarness(t *testing.T) {
	k, f, a := accountFixture(t)
	k.config.WorkerDataStorageClass = "tools"
	k.config.WorkerDataSize = "10Gi"
	k.config.WorkerDataInitImage = "trusted-init"
	k.config.HermesWorkerImage = "hermes"
	create := func(r CreateRequest) *corev1.Pod {
		t.Helper()
		name := k.workerPodName(r.Name)
		delete(f.pods["test"], name)
		if _, err := k.Create(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		return f.pods["test"][name]
	}
	req := accountRequest(RuntimeChatGPT, false)
	p := create(req)
	name := workerDataClaim(metav1.GetControllerOf(p))
	pvc := a.claims[name]
	if pvc == nil || len(a.claims) != 2 || *pvc.Spec.StorageClassName != "tools" || pvc.Spec.Resources.Requests.Storage().String() != "10Gi" || !isolatedAccountPod(p, RuntimeChatGPT, true) {
		t.Fatal("data and login volumes must be distinct and compatible")
	}
	if len(p.Spec.InitContainers) != 1 || len(p.Spec.InitContainers[0].VolumeMounts) != 1 || p.Spec.InitContainers[0].VolumeMounts[0].Name != workerDataVolume {
		t.Fatal("init has access outside data volume")
	}
	if !validWorkerDataMount(p, accountContainer(p).VolumeMounts[2]) {
		t.Fatal("worker data missing")
	}
	bad := p.DeepCopy()
	accountContainer(bad).VolumeMounts[2].SubPath = "other"
	if isolatedAccountPod(bad, RuntimeChatGPT, true) {
		t.Fatal("unexpected subpath accepted")
	}
	bad = p.DeepCopy()
	bad.Spec.Volumes[len(bad.Spec.Volumes)-1].PersistentVolumeClaim.ClaimName = nativeVolume(RuntimeChatGPT, "worker-id")
	if isolatedAccountPod(bad, RuntimeChatGPT, true) {
		t.Fatal("account alias accepted")
	}
	create(req)
	r := accountRequest(RuntimeHermes, false)
	r.Env["GOCACHE"] = "/custom"
	replaced := create(r)
	got := map[string]string{}
	for _, v := range accountContainer(replaced).Env {
		got[v.Name] = v.Value
	}
	if got["GOCACHE"] != "/custom" || got["GOMODCACHE"] != "/opt/agent-data/cache/go-mod" || got["NPM_CONFIG_CACHE"] != "/opt/agent-data/cache/npm" {
		t.Fatal("wrong cache defaults")
	}
	if len(a.claims) != 2 || a.claims[name] != pvc {
		t.Fatal("failed to reuse original data across replacement")
	}
	req = accountRequest(RuntimeHermes, false)
	req.Owner.(*v1beta1.Worker).UID = "different"
	p = create(req)
	if len(a.claims) != 3 || workerDataClaim(metav1.GetControllerOf(p)) == name {
		t.Fatal("namesake inherited storage")
	}
	delete(f.pods["test"], k.workerPodName(req.Name))
	pvc.OwnerReferences[0].UID = "unrelated"
	if _, err := k.Create(t.Context(), accountRequest(RuntimeHermes, false)); err == nil {
		t.Fatal("accepted foreign claim")
	}
}

func TestWorkerDataOptInAndTemplateConflict(t *testing.T) {
	k, f, a := accountFixture(t)
	req := accountRequest(RuntimeCodex, false)
	if _, err := k.Create(t.Context(), req); err != nil || len(a.claims) != 0 {
		t.Fatal("created unsolicited PVC", err)
	}
	p := f.pods["test"][k.workerPodName(req.Name)]
	k.config.WorkerDataStorageClass = "tools"
	k.config.WorkerDataSize = "10Gi"
	k.config.WorkerDataInitImage = "trusted"
	for _, target := range []string{"/opt", "/opt/agent-data", "/opt/agent-data/tools"} {
		q := p.DeepCopy()
		c := accountContainer(q)
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "user", MountPath: target})
		if err := k.attachWorkerData(t.Context(), q, req); err == nil {
			t.Fatalf("accepted overlap %s", target)
		}
	}
	if err := k.attachWorkerData(t.Context(), p, accountRequest(RuntimeCodex, true)); err != nil || len(a.claims) != 0 {
		t.Fatal("manager changed", err)
	}
}
