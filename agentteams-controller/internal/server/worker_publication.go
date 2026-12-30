package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The Controller owns publication metadata only. No inference endpoint or
// model requests are served here.
type workerPublisher struct {
	deps ServerDeps
	mu   sync.Mutex
}

func publicationDomain(name string) string {
	suffix := strings.TrimSpace(os.Getenv("AGENTTEAMS_WORKER_API_DOMAIN"))
	if suffix == "" {
		suffix = "localhost"
	}
	return name + "." + suffix
}

func (p *workerPublisher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(status int, s string) { httputil.WriteError(w, status, s) }
	caller := authpkg.CallerFromContext(r.Context())
	if caller == nil || caller.Role != authpkg.RoleAdmin && caller.Role != authpkg.RoleManager {
		fail(403, "仅管理员和 Teamy 可管理 Worker API")
		return
	}
	hg, ok := p.deps.Gateway.(*gateway.HigressClient)
	if !ok || hg == nil || p.deps.KubeMode != "embedded" {
		fail(503, "当前仅支持内置 Higress 和 Docker Worker")
		return
	}
	name := r.PathValue("name")
	domain := publicationDomain(name)
	if !workerNamePattern.MatchString(name) || len(validation.IsDNS1123Subdomain(domain)) != 0 || len(name) > 63 {
		fail(400, "域名无效")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if r.Method == "POST" {
		p.mu.Lock()
		defer p.mu.Unlock()
	}
	var worker v1.Worker
	reader := p.deps.APIReader
	if reader == nil {
		reader = p.deps.Client
	}
	if err := reader.Get(ctx, client.ObjectKey{Name: name, Namespace: p.deps.Namespace}, &worker); err != nil {
		writeK8sError(w, "get worker", err)
		return
	}
	if !worker.DeletionTimestamp.IsZero() {
		fail(409, "Worker 正在删除")
		return
	}
	if active := worker.Annotations[v1.WorkerAPIDomain]; active != "" {
		if len(validation.IsDNS1123Subdomain(active)) != 0 || !strings.HasPrefix(active, name+".") {
			fail(409, "Worker 发布域名无效")
			return
		}
		domain = active
	}
	state, err := hg.WorkerAPIStatus(ctx, name, domain)
	if err != nil {
		fail(502, "无法读取网关发布状态")
		return
	}
	if r.Method == http.MethodGet {
		available := worker.Status.Phase == "Sleeping"
		if worker.Status.Phase == "Running" && worker.Spec.DesiredContainerMan() &&
			(worker.Spec.DeployMode == nil || *worker.Spec.DeployMode != v1.DeployModeEdge) {
			_, probeErr := gateway.WorkerListener(ctx, p.deps.ContainerPrefix+name, name)
			available = probeErr == nil
		}
		httputil.WriteJSON(w, 200, struct {
			gateway.WorkerAPI
			Available bool `json:"available"`
		}{state, available})
		return
	}
	var input struct {
		Action, Revision string
		DeferKey         bool
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF {
		fail(400, "请求格式无效")
		return
	}
	if caller.Role == authpkg.RoleManager && input.Action != "enable" && input.Action != "disable" {
		fail(403, "密钥操作仅限管理员")
		return
	}
	if input.Revision != state.Revision {
		fail(409, "配置已变化，请刷新")
		return
	}
	switch input.Action {
	case "enable", "disable", "rotate", "retire", "replace", "refresh":
	default:
		fail(400, "不支持的操作")
		return
	}
	mark := func(value string) error {
		if worker.Annotations[v1.WorkerAPIDomain] == value {
			return nil
		}
		if worker.Annotations == nil {
			worker.Annotations = map[string]string{}
		}
		if value == "" {
			delete(worker.Annotations, v1.WorkerAPIDomain)
		} else {
			worker.Annotations[v1.WorkerAPIDomain] = value
		}
		return p.deps.Client.Update(ctx, &worker)
	}
	ip := ""
	if input.Action != "disable" {
		if !worker.Spec.DesiredContainerMan() || worker.Spec.DeployMode != nil && *worker.Spec.DeployMode == v1.DeployModeEdge {
			fail(409, "需要本地托管 Worker")
			return
		}
		if waiting, e := service.WakeForTask(ctx, p.deps.Client, &worker, time.Now()); e != nil || waiting {
			fail(409, "Worker 尚未就绪，请在唤醒完成后重试")
			return
		}
		if worker.Status.Phase != "Running" || worker.Spec.DesiredState() != "Running" {
			fail(409, "Worker 未运行")
			return
		}
		ip, err = gateway.WorkerListener(ctx, p.deps.ContainerPrefix+name, name)
		if err != nil {
			fail(503, "未检测到 Worker 内部 API，请检查 Harness 适配器与监听端口")
			return
		}
		if !state.Enabled && input.Action != "enable" {
			fail(409, "请先开启 API")
			return
		}
		if err = mark(domain); err != nil {
			fail(409, "无法更新 Worker 发布标记")
			return
		}
	}
	if state.Enabled || input.Action != "disable" {
		action := input.Action
		if action == "enable" && (caller.Role == authpkg.RoleManager || input.DeferKey) {
			action = "provision"
		}
		result, e := hg.PublishWorkerAPI(ctx, name, domain, ip, action, input.Revision)
		if e != nil {
			if !state.Enabled {
				if check, readErr := hg.WorkerAPIStatus(ctx, name, domain); readErr == nil && !check.Enabled {
					_ = mark("")
				}
			}
			if errors.Is(e, gateway.ErrAPIConflict) {
				fail(409, "网关配置已变化，请刷新")
				return
			}
			fail(502, "网关更新失败，请刷新检查发布状态")
			return
		}
		state = result
	}
	if input.Action == "disable" && mark("") != nil {
		fail(409, "路由已关闭，请重试清除保活标记")
		return
	}
	httputil.WriteJSON(w, 200, state)
}
