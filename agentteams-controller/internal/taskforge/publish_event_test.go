package taskforge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientPublishEvent(t *testing.T) {
	var gotPath, gotKind, gotProject string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		gotKind, _ = body["event_kind"].(string)
		gotProject, _ = body["project_uid"].(string)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"accepted":true,"event_id":"01TEST"}`))
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	c.Token = "t"
	c.HTTP = srv.Client()
	cl := Claims{ActorType: ActorSystem, ActorID: "controller-signal", Audience: "a", IssuedAt: 1}
	if err := c.PublishEvent(context.Background(), cl, PublishEventRequest{
		EventKind: "project.pause", ProjectUID: "p1", Payload: map[string]any{"reason": "x"},
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if gotPath != "/internal/v1/events" || gotKind != "project.pause" || gotProject != "p1" {
		t.Fatalf("path=%s kind=%s project=%s", gotPath, gotKind, gotProject)
	}
	if err := c.PublishEvent(context.Background(), cl, PublishEventRequest{EventKind: "project.pause"}); err == nil {
		t.Fatal("missing project_uid must error")
	}
}
