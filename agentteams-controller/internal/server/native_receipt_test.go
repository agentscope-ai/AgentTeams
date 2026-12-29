package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

func TestDeviceReceiptSurvivesRestartWithoutGrant(t *testing.T) {
	store := ossfake.NewMemory()
	create := func() *secureInputs {
		return testSecureInputs(t, &gatewayAssets{resources: &ResourceHandler{oss: store}})
	}
	s := create()
	id := strings.Repeat("a", 32)
	req := &secureInput{ID: id, started: true, Status: "pending", ExpiresAt: time.Now().Add(time.Minute), PublicKey: []byte("private"), secureInputSpec: secureInputSpec{Provider: "chatgpt-worker", Name: "assistant-01", Recipient: siAdmin.MatrixUserID, Display: &secureInputDisplay{Description: "private challenge"}}}
	s.entries[id] = req
	if err := s.saveLoginReceipt(t.Context(), *req); err != nil {
		t.Fatal(err)
	}
	if got := siCall(create(), siAdmin, "GET", id, "", nil).Code; got != 410 {
		t.Fatal("restored pending login", got)
	}
	req.confirmDeviceLogin(*req)
	if err := s.saveLoginReceipt(t.Context(), *req); err != nil {
		t.Fatal(err)
	}
	raw, err := store.GetObject(t.Context(), s.loginReceiptKey(id))
	var record map[string]any
	if err != nil || json.Unmarshal(raw, &record) != nil || len(record) != 4 || strings.Contains(string(raw), "private") {
		t.Fatal("invalid receipt projection")
	}
	s = create()
	res := siCall(s, siAdmin, "GET", id, "", nil)
	got := decodeObject(res.Body.Bytes())
	if res.Code != 200 || got["status"] != "saved" || got["target"] != "assistant-01" || got["publicKey"] != nil || got["confirmedAt"] == nil {
		t.Fatal("receipt unavailable", res.Code, got)
	}
	other := siAdmin
	other.MatrixUserID = "@other:test"
	if code := siCall(s, other, "GET", id, "", nil).Code; code != 403 {
		t.Fatal("wrong recipient", code)
	}
	for _, action := range []string{"start", "logout", "cancel", "status"} {
		if code := siCall(s, siAdmin, "POST", id, action, nil).Code; code != 410 {
			t.Fatal("replayed receipt", action, code)
		}
	}
}

func TestDeviceReceiptWithoutOpenBrowser(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := ossfake.NewMemory()
		assets := &gatewayAssets{resources: &ResourceHandler{oss: store}}
		s := testSecureInputs(t, assets)
		id := strings.Repeat("c", 32)
		req := &secureInput{ID: id, started: true, loginAttempt: 1, Status: "pending", ExpiresAt: time.Now().Add(time.Minute), secureInputSpec: secureInputSpec{Provider: "chatgpt-worker", Name: "assistant-01", Recipient: siAdmin.MatrixUserID}}
		s.entries[id] = req
		calls := 0
		s.watchDeviceLogin(id, 1, func(_ context.Context, view *secureInput, action, code string) (backend.LoginResult, error) {
			calls++
			if action != "status" || code != "" || view.ID != id {
				t.Error("unexpected login operation")
			}
			if calls == 1 {
				return backend.LoginResult{Reason: "pending"}, nil
			}
			return backend.LoginResult{Authenticated: true}, nil
		})
		time.Sleep(21 * time.Second)
		synctest.Wait()
		if calls != 2 || !req.persisted {
			t.Fatal("watcher did not settle", calls)
		}
		if res := siCall(testSecureInputs(t, assets), siAdmin, "GET", id, "", nil); res.Code != 200 || decodeObject(res.Body.Bytes())["status"] != "saved" {
			t.Fatal("receipt unavailable after restart")
		}
	})
}
