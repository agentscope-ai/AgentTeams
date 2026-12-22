package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type podReads struct {
	client.Reader
	count  int
	denied bool
}

func (c *podReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Pod); ok {
		c.count++
		if c.denied {
			return errors.New("private details")
		}
	}
	return c.Reader.Get(ctx, key, obj, opts...)
}

func TestMonitoringWorkerExit(t *testing.T) {
	scheme := newProjectTestScheme(t)
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, query, want string
		reads             int
	}{
		{"restarted", "dev", "OOMKilled", 1},
		{"runtime name", "builder", "OOMKilled", 1},
		{"matrix identity", "user:@builder:example.org", "OOMKilled", 1},
		{"current exit wins", "dev", "Error", 1},
		{"sidecar only", "dev", "running", 1},
		{"no timestamp", "dev", "OOMKilled", 1},
		{"forbidden", "dev", "error", 1},
		{"foreign pod", "dev", "missing", 1},
		{"sandbox", "dev", "unsupported", 0},
		{"cluster sandbox", "dev", "unsupported", 0},
		{"observed sandbox", "dev", "unsupported", 0},
		{"observed pod", "dev", "OOMKilled", 1},
		{"waiting", "dev", "OOMKilled", 1},
		{"missing pod", "dev", "missing", 1},
		{"old owner", "dev", "missing", 1},
		{"other controller", "dev", "none", 0},
		{"external", "dev", "unsupported", 0},
		{"edge", "dev", "unsupported", 0},
		{"ambiguous", "dev", "none", 0},
		{"prefix", "de", "none", 0},
		{"no selector", "", "list", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			labels := map[string]string{v1beta1.LabelController: "local"}
			w := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dev", UID: "new", Labels: labels}}
			w.Spec.WorkerName = "builder"
			w.Status.MatrixUserID = "@builder:example.org"
			other := &v1beta1.Worker{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "a-dev", Labels: labels}}
			exit := &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137, FinishedAt: metav1.NewTime(time.Unix(1700000000, 0).UTC()), Message: "private details"}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "custom-dev", Labels: labels, OwnerReferences: []metav1.OwnerReference{{Name: w.Name, Kind: "Worker", UID: w.UID, Controller: ptr.To(true)}}}}
			pod.Spec.Containers = []corev1.Container{{Name: "worker", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("8Gi")}}}}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{
				{Name: "proxy", State: corev1.ContainerState{Terminated: exit.DeepCopy()}},
				{Name: "worker", RestartCount: 1, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}, LastTerminationState: corev1.ContainerState{Terminated: exit}},
			}
			s := &pod.Status.ContainerStatuses[1]
			switch test.name {
			case "current exit wins":
				s.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 137, FinishedAt: exit.FinishedAt}}
			case "sidecar only":
				s.LastTerminationState = corev1.ContainerState{}
			case "no timestamp":
				exit.FinishedAt = metav1.Time{}
			case "foreign pod":
				pod.Labels = nil
			case "observed sandbox":
				w.Status.BackendRuntime = "sandbox"
				w.Spec.BackendRuntime = ptr.To("pod")
			case "observed pod":
				w.Status.BackendRuntime = "pod"
				w.Spec.BackendRuntime = ptr.To("sandbox")
			case "sandbox":
				w.Spec.BackendRuntime = ptr.To(v1beta1.BackendRuntimeSandbox)
			case "waiting":
				s.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
			case "missing pod":
				pod.Namespace = "elsewhere"
			case "old owner":
				pod.OwnerReferences[0].UID = "old"
			case "other controller":
				w.Labels = nil
			case "external":
				w.Spec.ContainerManaged = ptr.To(false)
			case "edge":
				w.Spec.DeployMode = ptr.To(v1beta1.DeployModeEdge)
			case "ambiguous":
				other.Spec.WorkerName = "dev"
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(w, other, pod).Build()
			reader := &podReads{Reader: c, denied: test.name == "forbidden"}
			h := newMonitoringHandler(ServerDeps{Client: c, APIReader: reader, Namespace: "default", ControllerName: "local", KubeMode: "incluster", ContainerPrefix: "custom-"})
			rec := httptest.NewRecorder()
			if test.name == "cluster sandbox" {
				h.deps.DefaultBackendRuntime = "sandbox"
			}
			if test.want == "list" {
				h.snapshot(rec, httptest.NewRequest("GET", "/api/v1/monitoring?limit=1", nil))
				var list struct {
					Total int
					Items []monitoringTarget
				}
				if json.Unmarshal(rec.Body.Bytes(), &list) != nil || list.Total != 4 || len(list.Items) != 1 || list.Items[0].Availability != "unsupported" || reader.count != 0 {
					t.Fatal(rec.Body.String())
				}
				return
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v1/monitoring/worker/{name}", h.workerDetail)
			mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/monitoring/worker/"+url.PathEscape(test.query), nil))
			body := rec.Body.String()
			if strings.Contains(body, "private details") || reader.count != test.reads || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("pod reads=%d body=%s", reader.count, body)
			}
			if test.want == "none" {
				if rec.Code != 404 {
					t.Fatal(body)
				}
				return
			}
			var item struct {
				Name, MatchedWorker, Availability string
				Metrics                           *struct {
					State                                   string
					MemoryLimitBytes                        int64
					RestartCount                            int
					CPUPercent, MemoryUsageBytes, SampledAt any
					LastExit                                *struct {
						Reason, FinishedAt string
						ExitCode           int
						MemoryLimitBytes   *int64
					}
				}
			}
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &item) != nil || item.Name != "dev" || item.MatchedWorker != test.query {
				t.Fatal(body)
			}
			if test.want == "error" || test.want == "missing" || test.want == "unsupported" {
				if item.Availability != test.want || item.Metrics != nil {
					t.Fatal(body)
				}
				return
			}
			m := item.Metrics
			if item.Availability != "available" || m == nil || m.MemoryLimitBytes != 8<<30 || m.RestartCount != 1 || m.CPUPercent != nil || m.MemoryUsageBytes != nil || m.SampledAt != nil {
				t.Fatal(body)
			}
			if test.want == "running" {
				if m.LastExit != nil || m.State != "running" {
					t.Fatal(body)
				}
				return
			}
			if m.LastExit == nil || m.LastExit.Reason != test.want || m.LastExit.ExitCode != 137 || m.LastExit.MemoryLimitBytes != nil {
				t.Fatal(body)
			}
			wantTime := "2023-11-14T22:13:20Z"
			if test.name == "no timestamp" {
				wantTime = ""
			}
			wantState := "running"
			switch test.name {
			case "current exit wins":
				wantState = "terminated"
			case "waiting":
				wantState = "waiting"
			}
			if m.LastExit.FinishedAt != wantTime || m.State != wantState {
				t.Fatal(body)
			}
		})
	}
}
