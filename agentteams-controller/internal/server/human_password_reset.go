package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentials"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type humanPasswordResetter interface {
	UserID(localpart string) string
	ChangeUserPassword(ctx context.Context, token, username, current, next string) error
	ResetUserPassword(ctx context.Context, userID, password string) error
}

func canResetHumanPassword(human *v1beta1.Human) bool {
	return human.Labels[v1beta1.LabelSystemAdmin] != "true" &&
		human.Spec.IdentitySource == nil && human.Status.MatrixUserID != "" && human.DeletionTimestamp.IsZero()
}

func (h *ResourceHandler) ResetHumanPassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	caller := authpkg.CallerFromContext(ctx)
	if caller == nil || caller.Role != authpkg.RoleAdmin {
		httputil.WriteError(w, http.StatusForbidden, "仅管理员可以重置用户密码")
		return
	}
	if !h.passwordResetEnabled || h.passwordResetter == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "当前部署未启用用户密码重置")
		return
	}

	var input struct {
		NewPassword string `json:"newPassword"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input)
	length := utf8.RuneCountInString(input.NewPassword)
	if err != nil || length < 8 || length > 128 || strings.TrimSpace(input.NewPassword) == "" {
		httputil.WriteError(w, http.StatusBadRequest, "新密码需为 8–128 个字符")
		return
	}

	key := client.ObjectKey{Namespace: h.namespace, Name: r.PathValue("name")}
	var human v1beta1.Human
	if err := h.serviceFirstReader().Get(ctx, key, &human); err != nil {
		writeK8sError(w, "get human for password reset", err)
		return
	}
	if h.referenceOutOfScope(human.Labels) {
		httputil.WriteError(w, http.StatusNotFound, "用户不存在")
		return
	}
	userID := human.Status.MatrixUserID
	if !canResetHumanPassword(&human) || userID != h.passwordResetter.UserID(human.Spec.EffectiveUsername(human.Name)) {
		httputil.WriteError(w, http.StatusConflict, "此账号无法在用户列表中重置密码")
		return
	}
	if err := h.passwordResetter.ResetUserPassword(ctx, userID, input.NewPassword); err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "聊天服务未能确认密码重置")
		return
	}

	h.finishPasswordChange(ctx, key, &human, userID, caller, "human_password_reset")
	w.WriteHeader(http.StatusNoContent)
}

// finishPasswordChange clears the one-shot initial password and records the
// audit event after Matrix has accepted the password change. Failures to clear
// the status field do not undo an already-applied password change.
func (h *ResourceHandler) finishPasswordChange(ctx context.Context, key client.ObjectKey, human *v1beta1.Human, userID string, caller *authpkg.CallerIdentity, action string) {
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current v1beta1.Human
		if err := h.serviceFirstReader().Get(ctx, key, &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != human.UID || current.Status.MatrixUserID != userID || current.Status.InitialPassword == "" {
			return nil
		}
		current.Status.InitialPassword = ""
		return h.client.Status().Update(ctx, &current)
	}); err != nil {
		log.FromContext(ctx).Error(err, "password change succeeded but the old initial password could not be cleared", "user", key.Name)
	}
	if h.audit != nil {
		h.audit.Record(ctx, audit.Event{Who: caller.Username, Role: caller.Role, Target: key.Name, Action: action})
	}
	if h.authCache != nil {
		h.authCache.InvalidateCache()
	}
}

// ChangeOwnPassword lets a non-system-admin Human change their own password
// after proving the current password. All existing Matrix sessions are revoked
// by ResetUserPassword; the caller's connector must re-authenticate.
func (h *ResourceHandler) ChangeOwnPassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	caller := authpkg.CallerFromContext(ctx)
	if caller == nil || caller.Username == "" || caller.MatrixUserID == "" {
		httputil.WriteError(w, http.StatusUnauthorized, "a Matrix Human identity is required")
		return
	}
	if !h.passwordResetEnabled || h.passwordResetter == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "当前部署未启用用户密码修改")
		return
	}
	var input struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input); err != nil ||
		input.CurrentPassword == "" || input.CurrentPassword == input.NewPassword ||
		utf8.RuneCountInString(input.NewPassword) < 8 || utf8.RuneCountInString(input.NewPassword) > 128 ||
		strings.TrimSpace(input.NewPassword) == "" || strings.ContainsAny(input.NewPassword, "\x00\r\n") {
		httputil.WriteError(w, http.StatusBadRequest, "supply the current password and a different new password of 8–128 characters")
		return
	}
	key := client.ObjectKey{Namespace: h.namespace, Name: caller.Username}
	var human v1beta1.Human
	if err := h.serviceFirstReader().Get(ctx, key, &human); err != nil {
		if apierrors.IsNotFound(err) {
			httputil.WriteError(w, http.StatusUnauthorized, "当前登录账号不存在")
		} else {
			httputil.WriteError(w, http.StatusInternalServerError, "lookup current human failed")
		}
		return
	}
	if human.Labels[v1beta1.LabelSystemAdmin] == "true" {
		httputil.WriteError(w, http.StatusConflict, "系统管理员密码请通过管理员密码轮换修改")
		return
	}
	if !canResetHumanPassword(&human) || human.Status.MatrixUserID != caller.MatrixUserID {
		httputil.WriteError(w, http.StatusConflict, "当前账号不支持自助修改密码")
		return
	}
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		httputil.WriteError(w, http.StatusUnauthorized, "缺少当前会话令牌")
		return
	}
	token := strings.TrimPrefix(authHeader, "Bearer ")
	if err := h.passwordResetter.ChangeUserPassword(ctx, token, human.Spec.EffectiveUsername(human.Name), input.CurrentPassword, input.NewPassword); err != nil {
		var rateErr *credentials.RateLimitError
		if errors.As(err, &rateErr) {
			if rateErr.RetryAfter > 0 {
				seconds := int((rateErr.RetryAfter + time.Second - 1) / time.Second)
				w.Header().Set("Retry-After", strconv.Itoa(seconds))
			}
			httputil.WriteError(w, http.StatusTooManyRequests, "聊天服务暂时限流，请稍后重试")
		} else if errors.Is(err, credentials.ErrInvalidAdminPassword) {
			httputil.WriteError(w, http.StatusForbidden, "当前密码不正确")
		} else {
			httputil.WriteError(w, http.StatusBadGateway, "聊天服务未能确认密码修改")
		}
		return
	}
	h.finishPasswordChange(ctx, key, &human, human.Status.MatrixUserID, caller, "human_password_change")
	w.WriteHeader(http.StatusNoContent)
}
