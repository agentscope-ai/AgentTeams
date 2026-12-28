package backend

import (
	"context"
	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"testing"
)

type testAccounts struct {
	coreclient.PersistentVolumeClaimInterface
	claims   map[string]*corev1.PersistentVolumeClaim
	signedIn map[string]bool
	calls    int
}

func (a *testAccounts) PersistentVolumeClaims(string) coreclient.PersistentVolumeClaimInterface {
	return a
}
func (a *testAccounts) Get(_ context.Context, name string, _ metav1.GetOptions) (*corev1.PersistentVolumeClaim, error) {
	if c := a.claims[name]; c != nil {
		return c.DeepCopy(), nil
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumeclaims"}, name)
}
func (a *testAccounts) Create(_ context.Context, c *corev1.PersistentVolumeClaim, _ metav1.CreateOptions) (*corev1.PersistentVolumeClaim, error) {
	c.UID = types.UID("claim-" + c.Name)
	a.claims[c.Name] = c.DeepCopy()
	return c, nil
}
func (a *testAccounts) accountAction(_ context.Context, p *corev1.Pod, action, ticket string) ([]byte, error) {
	a.calls++
	id := p.Annotations[claimUIDAnnotation]
	switch action {
	case "start":
		a.signedIn[id] = true
		return []byte(`{"url":"https://auth.openai.com/codex/device","deviceCode":"AAAA-BBBB","reason":"private"}`), nil
	case "logout":
		delete(a.signedIn, id)
	}
	if a.signedIn[id] {
		return []byte(`{"authenticated":true,"reason":"private"}`), nil
	}
	return []byte("{}"), nil
}

func TestK8sCodexWorkerIsolation(t *testing.T) {
	ctx := context.Background()
	s := runtime.NewScheme()
	if err := v1beta1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	f := newFakeK8sCoreClient()
	k := NewK8sBackendWithClient(f, K8sConfig{Namespace: "test", ControllerName: "ctl", CodexAccountImage: "trusted", CodexAccountStorageClass: "private", CodexAccountSize: "1Gi"}, DefaultContainerPrefix, s)
	a := &testAccounts{claims: map[string]*corev1.PersistentVolumeClaim{}, signedIn: map[string]bool{}}
	k.accounts = a
	request := func(name, uid string) CreateRequest {
		w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID(uid), Labels: map[string]string{v1beta1.LabelController: "ctl"}}, Spec: v1beta1.WorkerSpec{Runtime: "codex", Subscription: "chatgpt"}}
		return CreateRequest{Name: name, Owner: w, Runtime: w.Spec.DeploymentRuntime(), Env: map[string]string{"OPENAI_API_KEY": "forbidden", "AGENTTEAMS_WORKER_NAME": name}}
	}
	for _, override := range []func(*CreateRequest){
		func(r *CreateRequest) { r.Image = "other" }, func(r *CreateRequest) { r.ServiceAccountName = "other" }, func(r *CreateRequest) { r.Owner = nil }, func(r *CreateRequest) { r.Env["AGENTTEAMS_AGENT_ROLE"] = "manager" },
	} {
		r := request("a", "first")
		override(&r)
		if _, err := k.Create(ctx, r); err == nil {
			t.Fatal("unsafe launch accepted")
		}
	}
	create := func(name, uid, pod string) *corev1.Pod {
		t.Helper()
		if _, err := k.Create(ctx, request(name, uid)); err != nil {
			t.Fatal(err)
		}
		p := f.pods["test"][k.workerPodName(name)]
		p.UID = types.UID(pod)
		p.Status.Phase = corev1.PodRunning
		env := map[string]string{}
		for _, e := range p.Spec.Containers[0].Env {
			env[e.Name] = e.Value
		}
		if env["OPENAI_API_KEY"] != "" || env["AGENTTEAMS_CODEX_SUBSCRIPTION"] != "1" || env["AGENTTEAMS_AUTH_TOKEN_FILE"] == "" {
			t.Fatal("bad account environment")
		}
		return p
	}
	const ticket = "0123456789abcdef0123456789abcdef"
	do := func(name, uid, action string) bool {
		t.Helper()
		r, err := k.ChatGPTLogin(ctx, name, uid, action, ticket, "")
		if err != nil || r.Reason != "" || (action == "start" && r.DeviceCode != "AAAA-BBBB") {
			t.Fatalf("unexpected %s result: %v", action, err)
		}
		return r.Authenticated
	}
	x, y := create("a", "first", "p1"), create("b", "second", "p2")
	if x.Spec.ServiceAccountName == y.Spec.ServiceAccountName || len(a.claims) != 2 {
		t.Fatal("shared identity")
	}
	do("a", "first", "start")
	if do("b", "second", "status") {
		t.Fatal("shared login")
	}
	do("b", "second", "start")
	delete(f.pods["test"], x.Name)
	x = create("a", "first", "p3")
	if !do("a", "first", "status") {
		t.Fatal("lost login after restart")
	}
	do("a", "first", "logout")
	if do("a", "first", "status") || !do("b", "second", "status") {
		t.Fatal("logout not isolated")
	}
	do("a", "first", "start")
	delete(f.pods["test"], x.Name)
	x = create("a", "third", "p4")
	if do("a", "third", "status") || len(a.claims) != 3 {
		t.Fatal("inherited account")
	}
	before := a.calls
	deny := func(uid, action, id, code string) {
		t.Helper()
		if _, err := k.ChatGPTLogin(ctx, "a", uid, action, id, code); err == nil || a.calls != before {
			t.Fatal("unexpected account execution")
		}
	}
	deny("first", "logout", ticket, "")
	deny("third", "exec", ticket, "")
	deny("third", "start", "bad", "")
	deny("third", "start", ticket, "secret")
	for _, change := range []func(*corev1.Pod){
		func(p *corev1.Pod) { p.Spec.ServiceAccountName = y.Spec.ServiceAccountName },
		func(p *corev1.Pod) { p.Spec.Containers[0].Image = "other" },
		func(p *corev1.Pod) { p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "sidecar"}) },
		func(p *corev1.Pod) { p.Annotations[claimUIDAnnotation] = "stale" },
		func(p *corev1.Pod) { p.Spec.Volumes = y.Spec.Volumes },
	} {
		p := x.DeepCopy()
		change(p)
		f.injectPod(p)
		deny("third", "status", ticket, "")
	}
	f.injectPod(x)
	a.claims[nativeVolume(RuntimeChatGPT, "third")].OwnerReferences[0].UID = "other"
	deny("third", "logout", ticket, "")
	delete(f.pods["test"], x.Name)
	if _, err := k.Create(ctx, request("a", "third")); err == nil {
		t.Fatal("reused foreign PVC")
	}
}

func TestK8sCodexAdmission(t *testing.T) {
	ctx := context.Background()
	k := &K8sBackend{}
	r := NewRegistry([]WorkerBackend{k})
	if r.ValidateWorkerSubscriptionImage(ctx, RuntimeChatGPT, "") == nil {
		t.Fatal("enabled by default")
	}
	k.config = K8sConfig{CodexAccountImage: "trusted", CodexAccountStorageClass: "private", CodexAccountSize: "20Gi"}
	if err := r.ValidateWorkerSubscriptionImage(ctx, RuntimeChatGPT, ""); err != nil {
		t.Fatal(err)
	}
	if r.ValidateWorkerSubscriptionImage(ctx, RuntimeChatGPT, "foreign") == nil || r.ValidateSubscriptionImage(ctx, RuntimeChatGPT, "") == nil || r.ValidateWorkerSubscriptionImage(ctx, RuntimeAntigravity, "") == nil {
		t.Fatal("unexpected subscription admission")
	}
}
