package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestServiceResourceReaderGetDocAndList(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/v1/resources/teams/t1", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer internal-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"kind":"Team","metadata":{"name":"t1"},"spec":{"workerMembers":[{"worker":"w1"}]}}`))
	})
	mux.HandleFunc("/internal/v1/resources/teams", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{{"metadata": map[string]any{"name": "t1"}}}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	r := NewServiceResourceReader(srv.URL, "internal-token")
	doc, found, err := r.GetDoc(context.Background(), "teams", "t1")
	if err != nil || !found {
		t.Fatalf("GetDoc: found=%v err=%v", found, err)
	}
	var teamDoc struct {
		Spec struct {
			WorkerMembers []struct {
				Worker string `json:"worker"`
			} `json:"workerMembers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(doc, &teamDoc); err != nil {
		t.Fatalf("decode doc: %v", err)
	}
	if len(teamDoc.Spec.WorkerMembers) != 1 || teamDoc.Spec.WorkerMembers[0].Worker != "w1" {
		t.Fatalf("workerMembers = %+v", teamDoc.Spec.WorkerMembers)
	}

	items, err := r.ListDocs(context.Background(), "teams")
	if err != nil {
		t.Fatalf("ListDocs: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
}

func TestServiceResourceReaderNilFailsClosed(t *testing.T) {
	var r *ServiceResourceReader
	if _, _, err := r.GetDoc(context.Background(), "teams", "t1"); err == nil {
		t.Fatal("nil reader GetDoc succeeded")
	}
	if _, err := r.ListDocs(context.Background(), "teams"); err == nil {
		t.Fatal("nil reader ListDocs succeeded")
	}
}
