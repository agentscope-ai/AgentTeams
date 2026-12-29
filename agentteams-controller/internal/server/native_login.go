package server

import (
	"context"
	"errors"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Each adapter declares its exact runtime, supported resource kinds and trusted
// Docker entry point. Never infer compatibility from a provider name supplied by a client.
type subscriptionAdapter struct {
	runtime, manager, worker string
	display                  secureInputDisplay
	login                    func(*backend.DockerBackend, context.Context, string, string, string, string, string) (backend.LoginResult, error)
}

func browserAdapter(runtime string) subscriptionAdapter {
	return subscriptionAdapter{runtime: runtime, worker: runtime + "-worker",
		display: secureInputDisplay{Title: "ChatGPT", Description: "在本机 Dashboard 打开 OpenAI 登录页。完成后返回此卡片。"},
		login: func(d *backend.DockerBackend, ctx context.Context, name, uid, action, ticket, code string) (backend.LoginResult, error) {
			return d.BrowserLogin(ctx, runtime, name, uid, action, ticket, code)
		}}
}

var subscriptions = []subscriptionAdapter{browserAdapter(backend.RuntimeQwenChatGPT), browserAdapter(backend.RuntimeDSHChatGPT), {
	runtime: backend.RuntimeQoderSubscription, worker: "qoder-subscription-worker",
	display: secureInputDisplay{Title: "Qoder", Description: "打开 Qoder 官方登录页，在手机或浏览器确认授权后返回此卡片。"},
	login:   (*backend.DockerBackend).QoderLogin,
}, {
	runtime: backend.RuntimeAntigravity, manager: "antigravity-manager", worker: "antigravity-worker",
	display: secureInputDisplay{Title: "Google Antigravity", Description: "使用个人 Google 账号登录。请将 Google 返回的一次性授权码填在下方。", Label: "授权码", SubmitLabel: "完成授权"},
	login:   (*backend.DockerBackend).NativeLogin,
}, {
	runtime: backend.RuntimeChatGPT, manager: "chatgpt-manager", worker: "chatgpt-worker",
	display: secureInputDisplay{Title: "ChatGPT", Description: "使用 ChatGPT 账号登录 Codex。请先在 ChatGPT 安全设置或工作区中启用设备码登录。"},
	login:   (*backend.DockerBackend).ChatGPTLogin,
}}

func subscriptionFor(provider string) *subscriptionAdapter {
	for i := range subscriptions {
		a := &subscriptions[i]
		if provider != "" && (provider == a.manager || provider == a.worker) {
			return a
		}
	}
	return nil
}

func nativeInput(provider string) bool { return subscriptionFor(provider) != nil }

type nativeDestination struct{ container, uid string }

func (s *secureInputs) nativeTarget(ctx context.Context, spec secureInputSpec) (inputBinding, nativeDestination, error) {
	key := client.ObjectKey{Namespace: s.namespace, Name: spec.Name}
	var dest nativeDestination
	var runtime string
	var obj client.Object
	adapter := subscriptionFor(spec.Provider)
	if adapter == nil {
		return inputBinding{}, dest, errors.New("unsupported subscription")
	}
	if spec.Provider == adapter.manager {
		var m v1.Manager
		obj = &m
		if err := s.reader.Get(ctx, key, obj); err != nil {
			return inputBinding{}, dest, err
		}
		runtime = backend.ResolveRuntime(m.Spec.DeploymentRuntime(), s.assets.resources.defaultManagerRuntime)
		dest.container = s.prefix.ManagerPodName(m.Name)
	} else {
		var w v1.Worker
		obj = &w
		if err := s.reader.Get(ctx, key, obj); err != nil {
			return inputBinding{}, dest, err
		}
		runtime = backend.ResolveRuntime(w.Spec.DeploymentRuntime(), s.assets.resources.defaultWorkerRuntime)
		dest.container = s.prefix.WorkerNamePrefix() + w.Name
	}
	dest.uid = string(obj.GetUID())
	if runtime != adapter.runtime || dest.uid == "" || obj.GetDeletionTimestamp() != nil {
		return inputBinding{}, dest, errors.New("member does not support this subscription")
	}
	endpoint := "native://" + spec.Provider + "/" + spec.Name
	return bindTarget(endpoint, []any{dest.uid, dest.container, obj.GetGeneration()}), dest, nil
}

// A model or effort update changes the generation after device authorization.
// Only a status read may follow that change, and only for the same member.
func (req *secureInput) permitsNativeAction(binding inputBinding, dest nativeDestination, action string) bool {
	if binding == req.binding {
		return true
	}
	return action == "status" && req.deviceLogin() && req.loginTarget.uid != "" && req.loginTarget == dest && req.binding.endpoint == binding.endpoint
}

func (req *secureInput) deviceLogin() bool {
	return req.Provider == "chatgpt-worker" || req.Provider == "chatgpt-manager"
}

func (s *secureInputs) nativeAction(ctx context.Context, req *secureInput, action, code string) (backend.LoginResult, error) {
	binding, dest, err := s.nativeTarget(ctx, req.secureInputSpec)
	if err != nil || !req.permitsNativeAction(binding, dest, action) || s.assets.resources.backend == nil {
		return backend.LoginResult{}, errors.New("native target unavailable")
	}
	b, err := s.assets.resources.backend.GetWorkerBackend(ctx, "docker")
	if err != nil {
		wb, _ := s.assets.resources.backend.GetWorkerBackend(ctx, "k8s")
		if k, ok := wb.(*backend.K8sBackend); ok {
			adapter := subscriptionFor(req.Provider)
			return k.SubscriptionLogin(ctx, adapter.runtime, req.Provider == adapter.manager, req.Name, dest.uid, action, req.ID, code)
		}
		return backend.LoginResult{}, err
	}
	docker, ok := b.(*backend.DockerBackend)
	if !ok {
		return backend.LoginResult{}, errors.New("native login requires Docker")
	}
	return subscriptionFor(req.Provider).login(docker, ctx, dest.container, dest.uid, action, req.ID, code)
}
