package backend

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/pkg/envproxy"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestK8sProjectedAccountSessions(t *testing.T) {
	for _, profile := range []string{RuntimeChatGPT, RuntimeAntigravity, RuntimeQoderSubscription, RuntimeQwenChatGPT, RuntimeDSHChatGPT} {
		t.Run(profile, func(t *testing.T) {
			ctx := t.Context()
			k, f, _ := accountFixture(t)
			k.config.AntigravityImage, k.config.QoderSubscriptionImage, k.config.QwenChatGPTImage, k.config.DSHChatGPTImage = "anti", "qoder", "qwen", "deepseek"
			k.config.EnvProxyImage = "trusted-sidecar"
			k.secrets = fake.NewSimpleClientset().CoreV1()
			r := accountRequest(profile, false)
			w := r.Owner.(*v1.Worker)

			if _, err := k.Create(ctx, r); err != nil {
				t.Fatal(err)
			}
			p := f.pods[k.namespace][k.workerPodName(r.Name)]
			w.Spec.SecureEnvRevision = strings.Repeat("b", 32)
			p.UID = "pod-1"
			p.Status.Phase = corev1.PodRunning
			r.PrivateEnv = map[string]string{"API_KEY": "fixture-private", "API_BASE_URL": "https://upstream.example/v1"}
			c, err := projectPrivateEnv(&r, profile == RuntimeAntigravity)
			if err != nil {
				t.Fatal(err)
			}
			session, err := k.attachEnvProxy(p, r, c)
			if err != nil {
				t.Fatal(err)
			}
			if !k.isolatedLoginPod(p, profile) {
				t.Fatal("login guard rejected trusted sidecar")
			}
			raw, _ := json.Marshal(p)
			if strings.Contains(string(raw), "fixture-private") || strings.Contains(string(raw), c.Authority.Key) || strings.Contains(string(raw), "upstream.example") {
				t.Fatal("private data entered Pod API")
			}
			worker := accountContainer(p)
			for _, m := range worker.VolumeMounts {
				if m.Name == envPrivate || m.Name == envSession {
					t.Fatal("private source mounted on Worker")
				}
			}
			for _, v := range p.Spec.Volumes {
				if v.Name == envPublic {
					for _, item := range v.Secret.Items {
						if item.Key == "envproxy.json" {
							t.Fatal("private session accessible to Worker")
						}
					}
				}
			}
			proxy := p.Spec.InitContainers[len(p.Spec.InitContainers)-1]
			if proxy.Image != "trusted-sidecar" || !slices.Contains(proxy.SecurityContext.Capabilities.Drop, "ALL") || proxy.StartupProbe == nil || len(proxy.VolumeMounts) != 2 || !ptr.Deref(proxy.SecurityContext.RunAsNonRoot, false) {
				t.Fatal("sidecar boundary")
			}
			if (len(p.Spec.InitContainers) == 1) != (profile == RuntimeAntigravity) {
				t.Fatal("wrong network mode")
			}
			bad := p.DeepCopy()
			accountContainer(bad).VolumeMounts[len(worker.VolumeMounts)-1].SubPath = "envproxy.json"
			if k.isolatedLoginPod(bad, profile) {
				t.Fatal("untrusted mount accepted")
			}
			if profile != RuntimeAntigravity {
				bad = p.DeepCopy()
				bad.Spec.InitContainers[0].Image = "foreign"
				if k.isolatedLoginPod(bad, profile) {
					t.Fatal("untrusted init accepted")
				}
			}
			if err = k.publishEnvProxy(ctx, p, session); err != nil {
				t.Fatal(err)
			}
			a, err := k.EnvAuthority(ctx, w.Name)
			if err != nil || a != c.Authority {
				t.Fatal("session unavailable", err)
			}
			if state, err := k.Status(ctx, w.Name); err != nil || state.EnvProxyID == "" {
				t.Fatal("live session not detected", err)
			}
			p.UID = "recreated"
			if _, err := k.EnvAuthority(ctx, w.Name); err == nil {
				t.Fatal("session reused across Pod identities")
			}
			if err := k.secrets.Secrets(k.namespace).Delete(ctx, session.Name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if state, err := k.Status(ctx, w.Name); err != nil || state.EnvProxyID != "" {
				t.Fatal("missing session did not trigger migration", err)
			}
			var mounted envproxy.Config
			if json.Unmarshal(session.Data["envproxy.json"], &mounted) != nil || mounted.Hosts != nil || mounted.Replacements != nil {
				t.Fatal("duplicated original secret")
			}
			dir := t.TempDir()
			if mounted.LoadMounted(dir) == nil {
				t.Fatal("proxy continued without Secret")
			}
			if err = json.Unmarshal(session.Data["envproxy.json"], &mounted); err != nil {
				t.Fatal(err)
			}
			for field, value := range r.PrivateEnv {
				if err = os.WriteFile(filepath.Join(dir, field), []byte(value), 0400); err != nil {
					t.Fatal(err)
				}
			}
			if err = mounted.LoadMounted(dir); err != nil || len(mounted.Replacements) != 1 || len(mounted.Hosts) != 1 {
				t.Fatal("failed to rehydrate", err)
			}
		})
	}
}

func TestK8sPrivateRejectUnsafeTemplate(t *testing.T) {
	k := newTestK8sBackend()
	for _, spec := range []corev1.PodSpec{{HostNetwork: true}, {HostPID: true}, {ShareProcessNamespace: ptr.To(true)}, {Volumes: []corev1.Volume{{Name: envPrivate}}}, {Containers: []corev1.Container{{Name: "worker", SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)}}}}} {
		if _, err := k.attachEnvProxy(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "example"}, Spec: spec}, CreateRequest{}, &envproxy.Config{}); err == nil {
			t.Fatal("unsafe template accepted")
		}
	}
}
