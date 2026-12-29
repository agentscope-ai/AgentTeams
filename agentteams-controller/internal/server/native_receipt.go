package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
)

var loginReceiptID = regexp.MustCompile("^[0-9a-f]{32}$")

// A receipt is a historical fact, never a grant. Keep a positive allowlist:
// no challenge, URL, key, OAuth data or user-supplied display text.
type loginReceipt struct {
	Provider    string    `json:"provider"`
	Name        string    `json:"name"`
	Recipient   string    `json:"recipient"`
	ConfirmedAt time.Time `json:"confirmedAt"`
}

func (s *secureInputs) loginReceiptKey(id string) string {
	return "controller/secure-input-receipts/" + s.namespace + "/" + id + ".json"
}

// Save before acknowledging success. Failed writes remain retryable on the
// same ticket without starting a second device login.
func (s *secureInputs) saveLoginReceipt(ctx context.Context, view secureInput) error {
	if !view.deviceLogin() || view.Status != "saved" || view.persisted {
		return nil
	}
	if s.assets == nil || s.assets.resources == nil || s.assets.resources.oss == nil || !loginReceiptID.MatchString(view.ID) {
		return errors.New("receipt store unavailable")
	}
	rec := loginReceipt{Provider: view.Provider, Name: view.Name, Recipient: view.Recipient, ConfirmedAt: view.ConfirmedAt}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err = s.assets.resources.oss.PutObject(ctx, s.loginReceiptKey(view.ID), data); err != nil {
		return err
	}
	s.mu.Lock()
	if current := s.entries[view.ID]; current != nil && current.Status == "saved" {
		current.persisted = true
	}
	s.mu.Unlock()
	return nil
}

func (s *secureInputs) serveLoginReceipt(w http.ResponseWriter, r *http.Request, caller *auth.CallerIdentity, id string) bool {
	if r.Method != http.MethodGet || !loginReceiptID.MatchString(id) || s.assets == nil || s.assets.resources == nil || s.assets.resources.oss == nil {
		return false
	}
	if caller.Role != auth.RoleAdmin && caller.Role != auth.RoleManager {
		return false
	}
	raw, err := s.assets.resources.oss.GetObject(r.Context(), s.loginReceiptKey(id))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	var rec loginReceipt
	if err != nil || json.Unmarshal(raw, &rec) != nil || rec.ConfirmedAt.IsZero() || rec.Recipient == "" {
		httputil.WriteError(w, 503, "login receipt unavailable")
		return true
	}
	if caller.Role != auth.RoleManager && caller.MatrixUserID != rec.Recipient {
		httputil.WriteError(w, 403, "wrong recipient")
		return true
	}
	spec := secureInputSpec{Name: rec.Name, Provider: rec.Provider, Recipient: rec.Recipient}
	view := secureInput{secureInputSpec: spec, ID: id, Target: rec.Name, Status: "saved", ConfirmedAt: rec.ConfirmedAt, ExpiresAt: rec.ConfirmedAt}
	if !view.deviceLogin() || !validInputName(spec) {
		return false
	}
	view.Endpoint = "native://" + rec.Provider + "/" + rec.Name
	display := subscriptionFor(rec.Provider).display
	view.Display = &display
	httputil.WriteJSON(w, 200, view)
	return true
}

// Complete an issued device challenge even when the browser is on the
// provider page. The timer holds no grant and stops on expiry or supersession.
func (s *secureInputs) watchDeviceLogin(id string, attempt uint64, login func(context.Context, *secureInput, string, string) (backend.LoginResult, error)) {
	time.AfterFunc(5*time.Second, func() {
		s.mu.Lock()
		req := s.entries[id]
		if req == nil || req.loginAttempt != attempt || !time.Now().Before(req.ExpiresAt) || req.persisted || (!req.started && req.Status != "saved") {
			s.mu.Unlock()
			return
		}
		view := *req
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if view.started && !view.nativeBusy {
			if result, err := login(ctx, &view, "status", ""); err == nil {
				if !result.Authenticated && result.Reason != "pending" {
					return
				}
				if result.Authenticated {
					s.mu.Lock()
					req.confirmDeviceLogin(view)
					view = *req
					s.mu.Unlock()
				}
			}
		}
		if view.Status == "saved" && s.saveLoginReceipt(ctx, view) == nil {
			return
		}
		s.watchDeviceLogin(id, attempt, login)
	})
}
