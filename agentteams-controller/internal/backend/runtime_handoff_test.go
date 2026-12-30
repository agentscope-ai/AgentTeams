package backend

import (
	"context"
	"encoding/json"
	"fmt"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRuntimeHandoffConflictNeverDeletesForeignDockerContainer(t *testing.T) {
	var deleted bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted = true
		}
		w.WriteHeader(http.StatusConflict)
	}))
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)
	if _, err := b.doCreate(t.Context(), "member", []byte("{}"), false); err == nil || deleted {
		t.Fatalf("name collision deleted a container: delete=%v err=%v", deleted, err)
	}
	labels := b.buildCreatePayload(CreateRequest{Runtime: "hermes", Labels: map[string]string{RuntimeHandoffLabel: "op"}}, "", 0, false).Labels
	if labels[RuntimeHandoffLabel] != "op" {
		t.Fatal("replacement missing handoff label")
	}
}

func TestRuntimeHandoffPodNeedsTerminalWorkerAndChildren(t *testing.T) {
	now := metav1.Now()
	uid := "source"
	id := uid + "/containerd://one/" + now.UTC().Format(time.RFC3339Nano)
	exited := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{StartedAt: now, FinishedAt: now, Reason: "Completed"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "source"}, Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{Name: "worker", ContainerID: "containerd://one", State: exited}, {Name: "sidecar", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}}}}}}
	if handoffPodTerminated(pod, id) {
		t.Fatal("running sidecar admitted stop confirmation")
	}
	pod.Status.ContainerStatuses[1].State = exited
	if !handoffPodTerminated(pod, id) || handoffPodTerminated(pod, uid+"/containerd://other/start") {
		t.Fatal("confirmation did not bind the original process")
	}
	pod.Spec.Containers = []corev1.Container{{Name: "worker"}, {Name: "sidecar"}, {Name: "unreported"}}
	if handoffPodTerminated(pod, id) {
		t.Fatal("unobserved sidecar admitted stop confirmation")
	}
	pod.Spec.Containers = nil
	pod.Status.ContainerStatuses[0].State.Terminated.Reason = "ContainerStatusUnknown"
	if handoffPodTerminated(pod, id) {
		t.Fatal("node loss declared a stopped process")
	}
}

func TestRuntimeHandoffK8sReadinessIsNotTargetFailure(t *testing.T) {
	now := metav1.Now()
	for _, tc := range []struct {
		reason, message string
	}{
		{"ContainersNotReady", "containers with unready status: [worker]"},
		{"ReadinessGatesNotReady", "corresponding condition of pod readiness gate not ready"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{UID: "target", Name: "agentteams-worker-alice", Namespace: "agentteams", Labels: map[string]string{RuntimeHandoffLabel: "op"}},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{{
						Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: tc.reason, Message: tc.message,
					}},
					ContainerStatuses: []corev1.ContainerStatus{{
						Name: "worker", ContainerID: "containerd://live",
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}},
					}},
				},
			}
			got, err := newTestK8sBackend(pod).Status(t.Context(), "alice")
			if err != nil || got.Status != StatusStarting || got.Message != tc.message || got.InstanceID == "" || got.TerminatedInstanceID != "" {
				t.Fatalf("running target must be able to register while waiting for readiness: %+v %v", got, err)
			}
			pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
			got, err = newTestK8sBackend(pod).Status(t.Context(), "alice")
			if err != nil || got.Status != StatusFailed || got.RawStatus != "CrashLoopBackOff" || got.InstanceID != "" {
				t.Fatalf("explicit container failure must take precedence: %+v %v", got, err)
			}
		})
	}
}

func TestRuntimeHandoffCanReplaceTerminalK8sTarget(t *testing.T) {
	now := metav1.Now()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "target", Name: "agentteams-worker-alice", Namespace: "agentteams", Labels: map[string]string{RuntimeHandoffLabel: "op"}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "worker", ContainerID: "containerd://dead",
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{StartedAt: now, FinishedAt: now, ExitCode: 137, Reason: "OOMKilled"}},
		}}},
	}
	b := newTestK8sBackend(pod)
	got, err := b.Status(t.Context(), "alice")
	id := "target/containerd://dead/" + now.UTC().Format(time.RFC3339Nano)
	if err != nil || got.Status != StatusFailed || got.TerminatedInstanceID != id || got.InstanceID != "" {
		t.Fatalf("terminal start unavailable for retry: %+v %v", got, err)
	}
	if stopped, err := b.StopRuntimeInstance(t.Context(), "alice", id); err != nil || !stopped {
		t.Fatalf("terminal target not recognized: %v %v", stopped, err)
	}
	if stopped, err := b.StopRuntimeInstance(t.Context(), "alice", id+"-other"); err == nil || stopped {
		t.Fatal("unrelated start accepted")
	}
	pod.Status.Phase = corev1.PodRunning
	if terminatedPodInstanceID(pod) != "" {
		t.Fatal("restartable container reported as terminal")
	}
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses[0].State.Terminated.Reason = "ContainerStatusUnknown"
	if terminatedPodInstanceID(pod) != "" {
		t.Fatal("unknown termination reported as exit")
	}
}

func TestRuntimeHandoffLiveDockerStopsToolChildBeforeNameReuse(t *testing.T) {
	socket, image := os.Getenv("AGENTTEAMS_HANDOFF_TEST_SOCKET"), os.Getenv("AGENTTEAMS_HANDOFF_TEST_IMAGE")
	if socket == "" || image == "" {
		t.Skip("set AGENTTEAMS_HANDOFF_TEST_SOCKET and AGENTTEAMS_HANDOFF_TEST_IMAGE to run with a disposable local container")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	name := fmt.Sprintf("at-test-1631-stop-%d", time.Now().UnixNano())
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", append([]string{"--host", "unix://" + socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %s %v", args[0], out, err)
		}
		return strings.TrimSpace(string(out))
	}
	start := func(runtime string) string {
		t.Helper()
		id := run("run", "--pull=never", "--detach", "--name", name, "--label", "agentteams.io/runtime="+runtime, "--entrypoint", "sh", image, "-c", "trap 'exit 0' TERM; sleep 120 & wait")
		t.Cleanup(func() { _ = exec.Command("docker", "--host", "unix://"+socket, "rm", "--force", id).Run() })
		return id
	}
	first := start("hermes")
	b := NewDockerBackend(DockerConfig{SocketPath: socket}, "")
	before, err := b.Status(ctx, name)
	if err != nil || before.ContainerID != first {
		t.Fatalf("source %v %v", before, err)
	}
	if top := run("top", first, "-eo", "pid,args"); !regexp.MustCompile(`(?m)^\s*[0-9]+\s+sleep 120\s*$`).MatchString(top) {
		t.Fatalf("tool child missing: %s", top)
	}
	if stopped, err := b.StopRuntimeInstance(ctx, name, before.InstanceID); err != nil || stopped {
		t.Fatalf("stop request %v %v", stopped, err)
	}
	if stopped, err := b.StopRuntimeInstance(ctx, name, before.InstanceID); err != nil || !stopped {
		t.Fatalf("stop observation %v %v", stopped, err)
	}
	if tasks := run("inspect", "--format", "{{.State.Pid}} {{.State.Status}}", first); tasks != "0 exited" {
		t.Fatal(tasks)
	}
	if gone, err := b.RemoveStoppedRuntime(ctx, name, before.InstanceID); err != nil || gone {
		t.Fatalf("delete request %v %v", gone, err)
	}
	if gone, err := b.RemoveStoppedRuntime(ctx, name, before.InstanceID); err != nil || !gone {
		t.Fatalf("deletion observation %v %v", gone, err)
	}
	second := start("codex")
	if _, err := b.RemoveStoppedRuntime(ctx, name, before.InstanceID); err == nil {
		t.Fatal("stale deletion accepted after name reuse")
	}
	after, err := b.Status(ctx, name)
	if err != nil || after.ContainerID != second || after.Runtime != "codex" || after.Status != StatusRunning {
		t.Fatalf("target %v %v", after, err)
	}
	run("kill", "--signal", "KILL", second)
	crash, err := b.ObserveRuntimeExit(ctx, name, after.InstanceID)
	if err != nil || !crash.Exited || crash.Successor != "" {
		t.Fatalf("unexpected crash observation %+v %v", crash, err)
	}
	run("start", second)
	restarted, err := b.Status(ctx, name)
	if err != nil || restarted.InstanceID == after.InstanceID {
		t.Fatalf("container did not get another boot %+v %v", restarted, err)
	}
	crash, err = b.ObserveRuntimeExit(ctx, name, after.InstanceID)
	if err != nil || !crash.Exited || crash.Successor != restarted.InstanceID {
		t.Fatalf("same-container restart was not distinguished %+v %v", crash, err)
	}
	t.Logf("crashed=%s successor=%s", after.InstanceID, restarted.InstanceID)

	t.Logf("source=%s source_pid_after_stop=0 target=%s target_runtime=%s", before.InstanceID, after.InstanceID, after.Runtime)
}

func TestRuntimeHandoffK8sUsesUIDAndWaitsForKubeletBeforeRemovingFinalizer(t *testing.T) {
	ctx := t.Context()
	now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	pod := &corev1.Pod{TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"}, ObjectMeta: metav1.ObjectMeta{Name: "worker-alice", Namespace: "default", UID: "source", ResourceVersion: "9", Finalizers: []string{"example.test/keep"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "worker", ContainerID: "containerd://source", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}}}}}}
	id := podInstanceID(pod)
	var deleted, absent bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/namespaces/default/pods/worker-alice" {
			t.Errorf("wrong pod path %s", r.URL.Path)
			w.WriteHeader(400)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if absent {
				w.WriteHeader(404)
				_ = json.NewEncoder(w).Encode(metav1.Status{Status: "Failure", Reason: metav1.StatusReasonNotFound, Code: 404})
				return
			}
		case http.MethodPatch:
			var patch struct {
				Metadata metav1.ObjectMeta `json:"metadata"`
			}
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || patch.Metadata.UID != pod.UID || patch.Metadata.ResourceVersion != pod.ResourceVersion {
				t.Errorf("unconditional finalizer patch %+v %v", patch, err)
				w.WriteHeader(409)
				return
			}
			pod.Finalizers = patch.Metadata.Finalizers
			pod.ResourceVersion = "10"
		case http.MethodDelete:
			var options metav1.DeleteOptions
			if err := json.NewDecoder(r.Body).Decode(&options); err != nil || options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != pod.UID || options.Preconditions.ResourceVersion == nil || *options.Preconditions.ResourceVersion != pod.ResourceVersion || options.GracePeriodSeconds != nil {
				t.Errorf("unconditional/forced delete %+v %v", options, err)
				w.WriteHeader(409)
				return
			}
			pod.DeletionTimestamp = &now
			deleted = true
		default:
			w.WriteHeader(400)
			return
		}
		_ = json.NewEncoder(w).Encode(pod)
	}))
	defer srv.Close()
	client, err := coreclient.NewForConfig(&rest.Config{Host: srv.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
	if err != nil {
		t.Fatal(err)
	}
	b := NewK8sBackendWithClient(&k8sCoreClientWrapper{client: client}, K8sConfig{Namespace: "default"}, "worker-", nil)
	if _, err = b.StopRuntimeInstance(ctx, "alice", "other/instance"); err == nil || deleted {
		t.Fatal("deleted a different Pod UID")
	}
	if stopped, err := b.StopRuntimeInstance(ctx, "alice", id); err != nil || stopped || !deleted || !slices.Contains(pod.Finalizers, runtimeStopFinalizer) {
		t.Fatalf("source stop order %v %+v %v", stopped, pod, err)
	}
	if stopped, err := b.StopRuntimeInstance(ctx, "alice", id); err != nil || stopped {
		t.Fatalf("API deletion was counted as exit %v %v", stopped, err)
	}
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{StartedAt: now, FinishedAt: now, Reason: "Error"}}
	if stopped, err := b.StopRuntimeInstance(ctx, "alice", id); err != nil || !stopped {
		t.Fatalf("kubelet exit %v %v", stopped, err)
	}
	if gone, err := b.RemoveStoppedRuntime(ctx, "alice", id); err != nil || gone || !slices.Equal(pod.Finalizers, []string{"example.test/keep"}) {
		t.Fatalf("premature name reuse or foreign finalizer removal %v %+v %v", gone, pod.Finalizers, err)
	}
	absent = true
	if gone, err := b.RemoveStoppedRuntime(ctx, "alice", id); err != nil || !gone {
		t.Fatalf("expected confirmed name absence %v %v", gone, err)
	}
	if stopped, err := b.StopRuntimeInstance(ctx, "alice", id); err == nil || stopped {
		t.Fatal("a disappearing Pod without observed termination was treated as stopped")
	}
}

func TestRuntimeHandoffDockerRejectsAmbiguousDeadSource(t *testing.T) {
	state := map[string]any{"Status": "dead", "StartedAt": "boot", "Pid": 41, "Running": true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("ambiguous source was removed")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "id", "State": state})
	}))
	defer srv.Close()
	b := newTestDockerBackend(t, srv.URL)
	for _, variant := range []string{"live-pid", "missing-pid"} {
		if variant == "missing-pid" {
			delete(state, "Pid")
			state["Running"] = false
		}
		if stopped, err := b.StopRuntimeInstance(t.Context(), "alice", "id/boot"); stopped || err == nil {
			t.Fatalf("%s declared stopped", variant)
		}
		if gone, err := b.RemoveStoppedRuntime(t.Context(), "alice", "id/boot"); gone || err == nil {
			t.Fatalf("%s permitted removal", variant)
		}
	}
}

func TestRuntimeHandoffK8sOrphanRequiresOriginalKubeletTermination(t *testing.T) {
	b, fake := newTestK8sBackendWithFake(K8sConfig{})
	first := metav1.NewTime(time.Now().UTC().Add(-time.Minute).Truncate(time.Second))
	second := metav1.NewTime(first.Add(time.Minute))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: b.workerPodName("a"), Namespace: b.namespace, UID: "pod"}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "worker", ContainerID: "containerd://first", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: first}}}}}}
	id := podInstanceID(pod)
	observe := func(exited, unknown bool, successor string) {
		t.Helper()
		got, err := b.ObserveRuntimeExit(t.Context(), "a", id)
		if err != nil || got.Exited != exited || got.Unconfirmed != unknown || got.Successor != successor {
			t.Fatalf("observation %+v %v", got, err)
		}
	}
	observe(false, true, "") // API absence cannot prove node-side exit.
	fake.injectPod(pod)
	observe(false, false, "")
	c := &pod.Status.ContainerStatuses[0]
	c.ContainerID = "containerd://second"
	c.State.Running.StartedAt = second
	fake.injectPod(pod)
	observe(false, true, "") // A changed container ID alone is not a termination receipt.
	c.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ContainerID: "containerd://first", StartedAt: first, FinishedAt: second, Reason: "Error"}
	fake.injectPod(pod)
	observe(true, false, podInstanceID(pod))
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "tool-runner"})
	fake.injectPod(pod)
	observe(false, true, "") // A worker-only restart cannot prove a tool sidecar exited.
}
