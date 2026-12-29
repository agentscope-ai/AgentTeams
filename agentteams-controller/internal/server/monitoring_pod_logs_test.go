package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestMonitoringWorkerPodLogs(t *testing.T) {
	scheme := newProjectTestScheme(t)
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	worker := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Name: "dev", Namespace: "default", UID: "current"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "custom-dev", Namespace: "default", UID: "pod", OwnerReferences: []metav1.OwnerReference{{Kind: "Worker", Name: "dev", UID: worker.UID, Controller: ptr.To(true)}}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(worker, pod).Build()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/v1/namespaces/default/pods/custom-dev/log" || q.Get("container") != "worker" || q.Get("tailLines") != "12" || q.Get("limitBytes") != "1048577" || q.Get("sinceTime") != "2026-01-01T00:00:00Z" {
			t.Errorf("unexpected logs request %s", r.URL)
		}
		_, _ = w.Write([]byte("hello password=hidden\n"))
	}))
	defer srv.Close()
	k, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	h := newMonitoringHandler(ServerDeps{Client: c, Namespace: "default", KubeMode: "incluster", ContainerPrefix: "custom-", PodLogClient: k})
	check := func(name string, status int) {
		r := httptest.NewRequest("GET", "/logs?tail=12&since=2026-01-01T00:00:00Z", nil)
		r.SetPathValue("kind", "worker")
		r.SetPathValue("name", name)
		w := httptest.NewRecorder()
		h.logs(w, r)
		if w.Code != status || strings.Contains(w.Body.String(), "hidden") || (status == 200) != strings.Contains(w.Body.String(), "hello") {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	check("dev", 200)
	check("custom-dev", 404)
	pod.OwnerReferences[0].UID = "previous"
	h.deps.APIReader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	check("dev", 404)
}
