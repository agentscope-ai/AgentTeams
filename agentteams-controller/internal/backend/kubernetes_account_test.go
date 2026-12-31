package backend

import (
	"context"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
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
func (a *testAccounts) accountAction(_ context.Context, p *corev1.Pod, action, ticket, code string) ([]byte, error) {
	a.calls++
	id := p.Annotations[claimUIDAnnotation]
	switch action {
	case "start":
		a.signedIn[id] = true
		switch p.Labels[v1beta1.LabelRuntime] {
		case RuntimeQwenPaw, RuntimeDeepSeekHarness:
			return []byte(`{"url":"https://auth.openai.com/api/accounts/authorize"}`), nil
		case RuntimeAntigravity:
			return []byte(`{"url":"https://accounts.google.com/o/oauth2/auth"}`), nil
		case RuntimeQoder:
			return []byte(`{"url":"https://qoder.com/device/selectAccounts?challenge=a&challenge_method=S256&nonce=c&machine_id=d&client_id=e"}`), nil
		}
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
	k, f, a := accountFixture(t)

	request := func(name, uid string) CreateRequest {
		w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID(uid), Labels: map[string]string{v1beta1.LabelController: "ctl"}}, Spec: v1beta1.WorkerSpec{Runtime: "codex", Subscription: "chatgpt"}}
		return CreateRequest{Name: name, Owner: w, Runtime: w.Spec.Runtime, Subscription: w.Spec.Subscription, Env: map[string]string{"OPENAI_API_KEY": "forbidden", "AGENTTEAMS_WORKER_NAME": name}}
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
		r, err := k.SubscriptionLogin(ctx, RuntimeChatGPT, false, name, uid, action, ticket, "")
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
		if _, err := k.SubscriptionLogin(ctx, RuntimeChatGPT, false, "a", uid, action, id, code); err == nil || a.calls != before {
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
		func(p *corev1.Pod) {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "sidecar", VolumeMounts: []corev1.VolumeMount{{Name: accountVolume}}})
		},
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
	k := &K8sBackend{config: K8sConfig{CodexWorkerImage: "trusted"}}
	r := NewRegistry([]WorkerBackend{k})
	if r.ValidateSubscriptionImage(ctx, RuntimeChatGPT, "") == nil {
		t.Fatal("enabled by default")
	}
	k.config = K8sConfig{CodexWorkerImage: "trusted", AccountStorageClass: "private", AccountSize: "20Gi"}
	if err := r.ValidateSubscriptionImage(ctx, RuntimeChatGPT, ""); err != nil {
		t.Fatal(err)
	}
	if r.ValidateSubscriptionImage(ctx, RuntimeChatGPT, "foreign") == nil || r.ValidateSubscriptionImage(ctx, RuntimeAntigravity, "") == nil {
		t.Fatal("unexpected subscription admission")
	}
}

func accountFixture(t *testing.T) (*K8sBackend, *fakeK8sCoreClient, *testAccounts) {
	t.Helper()
	s := runtime.NewScheme()
	if err := v1beta1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	f := newFakeK8sCoreClient()
	k := NewK8sBackendWithClient(f, K8sConfig{Namespace: "test", ControllerName: "ctl", AccountStorageClass: "private", AccountSize: "1Gi", CodexWorkerImage: "gateway"}, DefaultContainerPrefix, s)
	a := &testAccounts{claims: map[string]*corev1.PersistentVolumeClaim{}, signedIn: map[string]bool{}}
	k.accounts = a
	return k, f, a
}

func accountRequest(profile string, manager bool) CreateRequest {
	harness, service := v1beta1.RuntimeFields(profile)
	meta := metav1.ObjectMeta{Namespace: "test", Name: "default", UID: "worker-id", Labels: map[string]string{v1beta1.LabelController: "ctl"}}
	r := CreateRequest{Name: meta.Name, Runtime: harness, Subscription: service, Env: map[string]string{"AGENTTEAMS_WORKER_MATRIX_TOKEN": "member", "OPENAI_API_KEY": "forbidden"}}
	if manager {
		meta.UID = "manager-id"
		r.Owner = &v1beta1.Manager{ObjectMeta: meta, Spec: v1beta1.ManagerSpec{Runtime: harness, Subscription: service}}
		r.ContainerName = "agentteams-manager"
		r.Env["AGENTTEAMS_AGENT_ROLE"] = "manager"
	} else {
		r.Owner = &v1beta1.Worker{ObjectMeta: meta, Spec: v1beta1.WorkerSpec{Runtime: harness, Subscription: service}}
	}
	return r
}

func TestK8sAccountTemplates(t *testing.T) {
	k, f, a := accountFixture(t)

	template := func(raw string) {
		f.injectConfigMap(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "ctl"}, Data: map[string]string{AgentPodTemplateConfigMapKey: raw}})
	}
	ctx := context.Background()
	template(`spec:
  volumes:
  - name: workspace
    persistentVolumeClaim:
      claimName: agentteams-native-workspace
  containers:
  - name: worker
    volumeMounts:
    - name: workspace
      mountPath: /workspace
`)
	r := accountRequest(RuntimeCodex, false)
	if _, err := k.Create(ctx, r); err != nil {
		t.Fatal(err)
	}
	name := k.workerPodName(r.Name)
	if p := f.pods["test"][name]; p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "agentteams-native-workspace" || len(a.claims) > 0 || p.Spec.Containers[0].Image != "gateway" {
		t.Fatal("ordinary Worker changed")
	}
	delete(f.pods["test"], name)
	template("spec:\n  volumes:\n  - name: foreign\n    persistentVolumeClaim:\n      claimName: " + nativeVolume(RuntimeChatGPT, "other"))
	if _, err := k.Create(ctx, r); err == nil {
		t.Fatal("allowed cross-account volume")
	}
	foreign := nativeVolume(RuntimeChatGPT, "other")
	a.claims[foreign] = &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: foreign, UID: "user-claim"}}
	if _, err := k.Create(ctx, r); err != nil {
		t.Fatal("unrelated user PVC rejected", err)
	}
	delete(f.pods["test"], name)
	a.claims[foreign].Labels = map[string]string{accountClaimLabel: "true"}
	if _, err := k.Create(ctx, r); err == nil {
		t.Fatal("account PVC accepted")
	}
	template(`spec:
  initContainers:
  - {name: setup, image: helpers}
  containers:
  - name: worker
    startupProbe: {tcpSocket: {port: 8080}}
    readinessProbe: {httpGet: {path: /ready, port: 8080}}
    livenessProbe: {grpc: {port: 8081}}
  - {name: metrics, image: helpers}
`)
	if _, err := k.Create(ctx, accountRequest(RuntimeChatGPT, false)); err != nil {
		t.Fatal(err)
	}
	p := f.pods["test"][name]
	c := p.Spec.Containers[0]
	if len(p.Spec.Containers) != 2 || len(p.Spec.InitContainers) != 1 || c.StartupProbe == nil || c.ReadinessProbe == nil || c.LivenessProbe == nil || !isolatedAccountPod(p, RuntimeChatGPT, true) {
		t.Fatal("lost compatible template")
	}
	for _, change := range []func(*corev1.Pod){
		func(p *corev1.Pod) { p.Spec.Containers[1].VolumeMounts = []corev1.VolumeMount{{Name: accountVolume}} },
		func(p *corev1.Pod) {
			p.Spec.InitContainers[0].VolumeMounts = []corev1.VolumeMount{{Name: "agentteams-token"}}
		},
		func(p *corev1.Pod) {
			p.Spec.Containers[0].ReadinessProbe.Exec = &corev1.ExecAction{Command: []string{"id"}}
		},
		func(p *corev1.Pod) { p.Spec.ShareProcessNamespace = boolPtr(true) },
		func(p *corev1.Pod) {
			p.Spec.Containers[1].SecurityContext = &corev1.SecurityContext{Privileged: boolPtr(true)}
		},
		func(p *corev1.Pod) {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}})
		},
	} {
		bad := p.DeepCopy()
		change(bad)
		if isolatedAccountPod(bad, RuntimeChatGPT, true) {
			t.Fatal("unsafe template allowed")
		}
	}
}

func TestK8sAccountAdapters(t *testing.T) {
	for _, profile := range []string{RuntimeChatGPT, RuntimeAntigravity, RuntimeQoderSubscription, RuntimeQwenChatGPT, RuntimeDSHChatGPT} {
		t.Run(profile, func(t *testing.T) {
			k, f, a := accountFixture(t)
			k.config.AntigravityImage, k.config.QoderSubscriptionImage, k.config.QwenChatGPTImage, k.config.DSHChatGPTImage = "anti", "qoder", "qwen", "deepseek"
			ctx := context.Background()
			for _, manager := range []bool{false, true} {
				r := accountRequest(profile, manager)
				_, err := k.Create(ctx, r)
				if manager && WorkerSubscription(profile) {
					if err == nil {
						t.Fatal("worker-only manager")
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				name, sa, kind, _ := k.accountIdentity(manager, r.Name)
				p := f.pods["test"][name]
				if p.Labels[v1beta1.LabelRuntime] != r.Runtime || p.Labels[labelSubscription] != r.Subscription {
					t.Fatal("expected separate Harness and subscription labels")
				}
				p.UID = types.UID(name)
				p.Status.Phase = corev1.PodRunning
				uid := string(r.Owner.GetUID())
				claim := a.claims[nativeVolume(profile, uid)]
				if claim == nil || metav1.GetControllerOf(claim).Kind != kind || p.Spec.ServiceAccountName != sa {
					t.Fatal("wrong membership")
				}
				c := p.Spec.Containers[0]
				if c.VolumeMounts[len(c.VolumeMounts)-1].MountPath != "/var/lib/"+profile {
					t.Fatal("incorrect account path")
				}
				env := map[string]string{}
				for _, e := range c.Env {
					env[e.Name] = e.Value
				}
				if env["OPENAI_API_KEY"] != "" || manager && env["AGENTTEAMS_MANAGER_MATRIX_TOKEN"] != "member" || BrowserSubscription(profile) && env["AGENTTEAMS_BROWSER_SUBSCRIPTION"] != profile || profile == RuntimeQoderSubscription && env["AGENTTEAMS_QODER_SUBSCRIPTION"] != "1" {
					t.Fatal("wrong environment")
				}
				call := func(action, code string) (LoginResult, error) {
					return k.SubscriptionLogin(ctx, profile, manager, r.Name, uid, action, "0123456789abcdef0123456789abcdef", code)
				}
				if res, err := call("status", ""); err != nil || res.Authenticated {
					t.Fatal("inherited login", err)
				}
				port := ""
				if BrowserSubscription(profile) {
					port = "8080"
					if _, err := call("start", ""); err == nil {
						t.Fatal("missing callback port")
					}
				}
				if res, err := call("start", port); err != nil || res.URL == "" {
					t.Fatal("start", err)
				}
				if _, err := call("submit", "mock-one-use-input"); (err == nil) != (BrowserSubscription(profile) || profile == RuntimeAntigravity) {
					t.Fatal("incorrect input policy")
				}
				if res, err := call("status", ""); err != nil || !res.Authenticated {
					t.Fatal("status", err)
				}
				if _, err := k.SubscriptionLogin(ctx, profile, !manager, r.Name, uid, "logout", "0123456789abcdef0123456789abcdef", ""); err == nil {
					t.Fatal("cross-role logout")
				}
			}
		})
	}
}

func TestK8sCodexAuthenticationSwitch(t *testing.T) {
	ctx := context.Background()
	k, f, a := accountFixture(t)
	for _, runtime := range []string{RuntimeCodex, RuntimeChatGPT} {
		r := accountRequest(runtime, false)
		r.Labels = map[string]string{labelSubscription: "spoofed"}
		created, err := k.Create(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		status, err := k.Status(ctx, r.Name)
		if err != nil {
			t.Fatal(err)
		}
		for _, result := range []*WorkerResult{created, status} {
			if result.Runtime != RuntimeCodex || result.Subscription != r.Subscription || !result.MatchesRuntime(runtime) || result.MatchesRuntime(RuntimeCodex) == result.MatchesRuntime(RuntimeChatGPT) {
				t.Fatalf("incorrect identity %+v", result)
			}
		}
		pod := f.pods["test"][k.workerPodName(r.Name)]
		if pod.Spec.Containers[0].Image != k.config.CodexWorkerImage || (len(a.claims) > 0) != (r.Subscription != "") {
			t.Fatal("authentication must only affect account storage and login")
		}
		delete(f.pods["test"], pod.Name)
	}
	for _, pair := range [][2]string{{RuntimeCodex, ""}, {RuntimeChatGPT, ""}, {RuntimeCodex, "unknown"}, {RuntimeQwenPaw, "chatgpt"}} {
		r := accountRequest(RuntimeChatGPT, false)
		r.Runtime, r.Subscription = pair[0], pair[1]
		if _, err := k.Create(ctx, r); err == nil {
			t.Fatalf("accepted invalid or mismatched identity %v", pair)
		}
	}
}

func TestK8sAccountSetupErrors(t *testing.T) {
	for _, tc := range []struct{ image, class, size, want string }{
		{"", "private", "1Gi", "Harness image"},
		{"trusted", "  ", "1Gi", "AGENTTEAMS_K8S_ACCOUNT_STORAGE_CLASS"},
		{"trusted", "private", "0Gi", "AGENTTEAMS_K8S_ACCOUNT_SIZE"},
	} {
		k := &K8sBackend{config: K8sConfig{CodexWorkerImage: tc.image, AccountStorageClass: tc.class, AccountSize: tc.size}}
		if err := k.validateAccountImage(RuntimeChatGPT, ""); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want %q, got %v", tc.want, err)
		}
	}
}
