package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestAssistantPublicCard(t *testing.T) {
	coord, caller, route := assistantFixture(t, "qwenpaw")
	h := coord.assistant
	sent := 0
	h.send = func(_ context.Context, _, _, _, _ string, m map[string]any) (string, error) {
		sent++
		b, _ := json.Marshal(m)
		if strings.Contains(string(b), "private-note") || !strings.Contains(string(b), `"headline":"Update"`) || m["body"] != "full" {
			t.Fatalf("wrong public payload: %s", b)
		}
		return "$sent", nil
	}
	card := map[string]any{"headline": "Update", "version": 1, "preview": "short", "actions": []any{map[string]string{"label": "Ask", "draft": "Explain"}}}
	input := map[string]any{"owner": route.owner, "requestId": "card-1", "text": "full", "summary": "private-note", "card": card}
	send := func(want int) {
		t.Helper()
		w := assistantCall(h, caller, "POST", "messages?team=alpha", input)
		if w.Code != want {
			t.Fatalf("%d: %s", w.Code, w.Body.String())
		}
	}
	card["sources"] = []any{map[string]string{"label": "x", "url": "javascript:alert(1)"}}
	send(400)
	delete(card, "sources")
	send(200)
	send(200)
	card["preview"] = "changed"
	send(409)
	if sent != 1 {
		t.Fatalf("sent %d times", sent)
	}
}
