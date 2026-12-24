package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"k8s.io/apimachinery/pkg/types"
)

func TestCreateExternalAgentRoleVocabulary(t *testing.T) {
	h, k8s, _, _ := newExternalAgentTestKit(t, nil)
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.CreateExternalAgent(rec, extRequest(http.MethodPost, "/api/v1/agents", body))
		return rec
	}

	// "secretary" is the canonical role-model spelling; the CR/public slot is
	// "assistant" and the stored CR keeps that slot so the controller's
	// permission matrix and existing clients stay unchanged.
	rec := post(`{"name":"sec-alias","ownerHuman":"owner","role":"secretary"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("secretary alias create = %d %s", rec.Code, rec.Body.String())
	}
	var obj v1beta1.ExternalAgent
	if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "sec-alias"}, &obj); err != nil {
		t.Fatalf("get stored agent: %v", err)
	}
	if obj.Spec.Role != v1beta1.ExternalAgentRoleAssistant {
		t.Fatalf("stored CR role = %q, want assistant slot", obj.Spec.Role)
	}

	// Reserved roles and a missing role stay rejected (role is explicit).
	for name, body := range map[string]string{
		"consultant":   `{"name":"bad-1","ownerHuman":"owner","role":"consultant"}`,
		"observer":     `{"name":"bad-2","ownerHuman":"owner","role":"observer"}`,
		"missing-role": `{"name":"bad-3","ownerHuman":"owner"}`,
	} {
		rec := post(body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}
}
