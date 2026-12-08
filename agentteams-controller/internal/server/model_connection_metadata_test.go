package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestSharedModelConnectionDescriptions(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).Build()
	resources := NewResourceHandler(kube, "test", nil, "", nil)
	instance := map[string]any{"name": "qwen-prod", "tokens": []string{"secret"}}
	gateway := &assetGateway{responses: map[string]any{
		"GET providers/":          []any{instance, map[string]any{"name": "another"}},
		"GET providers/qwen-prod": instance,
		"GET providers/another":   map[string]any{"name": "another"},
	}}
	bot := &gatewayAssets{gateway: gateway, resources: resources}
	dashboard := NewGatewayHandler(gateway)
	dashboard.resources = resources
	request := func(method, name string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/", nil)
		req.SetPathValue("resource", "providers")
		req.SetPathValue("name", name)
		w := httptest.NewRecorder()
		dashboard.ManageAI(w, req)
		return w
	}
	expectDescription := func(w *httptest.ResponseRecorder, want string) {
		t.Helper()
		if w.Code != http.StatusOK || (want == "" && strings.Contains(w.Body.String(), `"description"`)) ||
			(want != "" && !strings.Contains(w.Body.String(), `"description":"`+want+`"`)) || strings.Contains(w.Body.String(), "secret") {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}

	expectDescription(request("GET", ""), "")
	w := assetRequest(t, bot, "models", `{"action":"save","input":{"name":"中文","type":"openai","tokens":["secret"],"description":"说明"}}`)
	if w.Code != 400 || len(gateway.calls) != 1 {
		t.Fatalf("invalid ID reached gateway: %d %v", w.Code, gateway.calls)
	}
	expectDescription(assetRequest(t, bot, "models", `{"action":"save","input":{"name":"qwen-prod","type":"openai","tokens":["secret"],"description":"生产模型"}}`), "生产模型")
	if _, ok := gateway.payloads["POST providers/"]["description"]; ok {
		t.Fatal("description leaked to gateway")
	}
	expectDescription(request("GET", ""), "生产模型")
	expectDescription(assetRequest(t, bot, "models", `{"action":"get","name":"qwen-prod"}`), "生产模型")

	gateway.calls = nil
	expectDescription(assetRequest(t, bot, "models", `{"action":"save-with-description","update":true,"input":{"name":"qwen-prod","description":"新备注"}}`), "新备注")
	if !reflect.DeepEqual(gateway.calls, []string{"GET providers/qwen-prod"}) {
		t.Fatal(gateway.calls)
	}
	if err := resources.saveModelDescription(ctx, "another", "另一个"); err != nil {
		t.Fatal(err)
	}
	var cm corev1.ConfigMapList
	if err := kube.List(ctx, &cm, client.InNamespace("test")); err != nil || len(cm.Items) != 1 || cm.Items[0].Name != modelConnectionMetadataName {
		t.Fatalf("expected one ConfigMap: %#v, %v", cm.Items, err)
	}
	expectDescription(assetRequest(t, bot, "models", `{"action":"save","update":true,"input":{"name":"qwen-prod","description":""}}`), "")
	expectDescription(request("GET", "qwen-prod"), "")
	expectDescription(request("GET", "another"), "另一个")

	if err := resources.saveModelDescription(ctx, "qwen-prod", "旧备注"); err != nil {
		t.Fatal(err)
	}
	gateway.fail = "DELETE providers/qwen-prod"
	if w := request("DELETE", "qwen-prod"); w.Code != 502 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	expectDescription(request("GET", "qwen-prod"), "旧备注")
	gateway.fail = ""
	if w := request("DELETE", "qwen-prod"); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	expectDescription(request("GET", "qwen-prod"), "")
	expectDescription(request("GET", "another"), "另一个")
}
