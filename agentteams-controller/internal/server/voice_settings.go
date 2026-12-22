package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const voiceConfigName = "agentteams-navigation-model"

type voiceSettings struct {
	resources             *ResourceHandler
	url, fallback, legacy string
	manager               func(context.Context) string
	key                   func(context.Context, string) (string, error)
}
type voiceBinding struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func (h *voiceSettings) read(ctx context.Context) (*corev1.ConfigMap, voiceBinding, error) {
	r := h.resources.referenceReader()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: voiceConfigName, Namespace: h.resources.namespace}}
	if r == nil {
		return nil, voiceBinding{}, errors.New("storage unavailable")
	}
	err := r.Get(ctx, client.ObjectKeyFromObject(cm), cm)
	if apierrors.IsNotFound(err) {
		return cm, voiceBinding{Model: h.legacy}, nil
	}
	return cm, voiceBinding{cm.Data["provider"], cm.Data["model"]}, err
}

func (h *voiceSettings) effective(ctx context.Context, b voiceBinding) string {
	if b.Model != "" {
		return b.Model
	}
	if m := h.manager(ctx); m != "" {
		return m
	}
	return h.fallback
}

func (h *voiceSettings) valid(ctx context.Context, b voiceBinding) bool {
	v := h.resources.modelBindingValidator
	return v != nil && validModelName(b.Provider) && b.Model != "" && v.ValidateModelBinding(ctx, b.Provider, b.Model) == nil
}

func (h *voiceSettings) resolve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, b, err := h.read(ctx)
	if err != nil || (b.Provider != "" && !h.valid(ctx, b)) {
		httputil.WriteError(w, 503, "语音导航模型连接不可用，请检查设置")
		return
	}
	newVoiceNavigationHandler(h.url, h.fallback, b.Model, h.key, h.manager).ServeHTTP(w, r)
}

func (h *voiceSettings) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	if caller := auth.CallerFromContext(ctx); caller == nil || caller.Role != auth.RoleAdmin {
		httputil.WriteError(w, 403, "仅管理员可以配置语音导航模型")
		return
	}
	cm, b, err := h.read(ctx)
	if err != nil {
		httputil.WriteError(w, 503, "读取语音导航设置失败")
		return
	}
	if r.Method == "PUT" {
		var in struct {
			Provider, Model *string
			Revision        *string
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil || json.Unmarshal(body, &in) != nil || in.Provider == nil || in.Model == nil || in.Revision == nil {
			httputil.WriteError(w, 400, "请提供连接、模型和配置版本")
			return
		}
		if *in.Revision != cm.ResourceVersion {
			httputil.WriteError(w, 409, "设置已更新，请重新打开")
			return
		}
		b = voiceBinding{strings.TrimSpace(*in.Provider), strings.TrimSpace(*in.Model)}
		if b != (voiceBinding{}) {
			if !h.valid(ctx, b) {
				httputil.WriteError(w, 400, "请检查模型连接及其路由是否匹配")
				return
			}
			if h.key == nil || h.url == "" {
				httputil.WriteError(w, 503, "模型网关不可用")
				return
			}
			c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			result, status, detail := voiceCompletion(ctx, c, h.url, h.key, b.Model, voiceNavigationPrompt, map[string]any{"text": "打开首页", "page": "home", "hasCurrentTask": false})
			if status != 200 {
				httputil.WriteError(w, status, detail)
				return
			}
			var action voiceNavigationAction
			if json.Unmarshal([]byte(result), &action) != nil || action.Action != "open_page" || action.Target != "home" {
				httputil.WriteError(w, 502, "模型未通过语音导航测试，原设置已保留")
				return
			}
		}
		cm.Data = map[string]string{"provider": b.Provider, "model": b.Model}
		if cm.ResourceVersion == "" {
			err = h.resources.client.Create(ctx, cm)
		} else {
			err = h.resources.client.Update(ctx, cm)
		}
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			httputil.WriteError(w, 409, "设置已更新，请重新打开")
			return
		}
		if err != nil {
			httputil.WriteError(w, 503, "保存语音导航设置失败")
			return
		}
	}
	httputil.WriteJSON(w, 200, map[string]string{"provider": b.Provider, "model": b.Model, "effectiveModel": h.effective(ctx, b), "revision": cm.ResourceVersion})
}
