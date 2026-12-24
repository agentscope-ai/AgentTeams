package main

import "testing"

func TestParseKVFlags(t *testing.T) {
	got, err := parseKVFlags([]string{"id=t1", "cid=cp1=x"})
	if err != nil {
		t.Fatal(err)
	}
	if got["id"] != "t1" || got["cid"] != "cp1=x" {
		t.Fatalf("got %#v", got)
	}
	if _, err := parseKVFlags([]string{"broken"}); err == nil {
		t.Fatal("expected error for non key=value")
	}
}

func TestResolveOperationPath(t *testing.T) {
	path, err := resolveOperationPath("/api/v1/tasks/{id}/claim", map[string]string{"id": "t1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/api/v1/tasks/t1/claim" {
		t.Fatalf("path = %q", path)
	}
	path, err = resolveOperationPath("/api/v1/tasks", nil, map[string]string{"project_uid": "p1", "limit": "5"})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/api/v1/tasks?limit=5&project_uid=p1" {
		t.Fatalf("path = %q", path)
	}
	if _, err := resolveOperationPath("/api/v1/loops/{id}/pause", nil, nil); err == nil {
		t.Fatal("expected missing path parameter error")
	}
}
