package server

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var siAdmin = auth.CallerIdentity{Role: auth.RoleAdmin, MatrixUserID: "@alice:test"}
var siManager = auth.CallerIdentity{Role: auth.RoleManager}

func testSecureInputs(t *testing.T, assets *gatewayAssets) *secureInputs {
	a, b := &v1.Human{}, &v1.Human{}
	a.Name, a.Namespace, a.Status.MatrixUserID, a.Spec.PermissionLevel = "alice", "default", siAdmin.MatrixUserID, 1
	b.Name, b.Namespace, b.Status.MatrixUserID, b.Spec.PermissionLevel = "bob", "default", "@bob:test", 2
	reader := fake.NewClientBuilder().WithScheme(newServerTestScheme(t)).WithObjects(a, b).Build()
	return newSecureInputs(assets, reader, "default")
}

func TestSecureInputRecipientBeforeIssuance(t *testing.T) {
	s := testSecureInputs(t, &gatewayAssets{})
	for _, id := range []string{"@bob:test", "@alice:other", "@unknown:test"} {
		w := siCall(s, siManager, "POST", "", "", map[string]string{"name": "fresh", "provider": "github", "recipient": id})
		if w.Code != 403 || len(s.entries) != 0 {
			t.Fatal(id, w.Code)
		}
	}
}

func siCall(s *secureInputs, user auth.CallerIdentity, method, id, action string, payload any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(payload)
	r := httptest.NewRequest(method, "/api/v1/secure-inputs", bytes.NewReader(b))
	r.SetPathValue("id", id)
	r.SetPathValue("action", action)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.CallerKeyForTest(), &user)))
	return w
}

func siStart(t *testing.T, s *secureInputs, provider string) (string, string) {
	t.Helper()
	spec := map[string]string{"recipient": siAdmin.MatrixUserID, "name": "fresh", "provider": provider}
	if provider != "github" {
		spec["model"] = "team-chat"
	}
	w := siCall(s, siManager, "POST", "", "", spec)
	if w.Code != 201 || strings.Contains(w.Body.String(), "publicKey") {
		t.Fatal(w.Code, w.Body)
	}
	id := textField(decodeObject(w.Body.Bytes())["id"])
	w = siCall(s, siAdmin, "GET", id, "", nil)
	pub := textField(decodeObject(w.Body.Bytes())["publicKey"])
	if w.Code != 200 || len(id) != 32 || pub == "" {
		t.Fatal(w.Code, w.Body)
	}
	return id, pub
}

func siEncrypt(t *testing.T, id, der, value string) map[string][]byte {
	t.Helper()
	b, _ := base64.StdEncoding.DecodeString(der)
	pub, err := x509.ParsePKIXPublicKey(b)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	rand.Read(key)
	wrapped, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pub.(*rsa.PublicKey), key, nil)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(block)
	iv := make([]byte, 12)
	rand.Read(iv)
	return map[string][]byte{"wrappedKey": wrapped, "iv": iv, "ciphertext": aead.Seal(nil, iv, []byte(value), []byte(id))}
}

func TestSecureInputLifecycle(t *testing.T) {
	g := &assetGateway{responses: map[string]any{"GET providers/fresh": nil}}
	s := testSecureInputs(t, &gatewayAssets{gateway: g, resources: NewResourceHandler(nil, "default", nil, "", nil).WithOSS(ossfake.NewMemory())})
	id, pub := siStart(t, s, "bailian")
	for _, other := range []auth.CallerIdentity{siManager, {Role: auth.RoleAdmin, MatrixUserID: "@bob:test"}, {Role: auth.RoleWorker, MatrixUserID: siAdmin.MatrixUserID}} {
		for _, action := range []string{"submit", "cancel"} {
			if w := siCall(s, other, "POST", id, action, nil); w.Code != 403 {
				t.Fatal(w.Code)
			}
		}
	}
	if w := siCall(s, siAdmin, "POST", id, "submit", siEncrypt(t, "other", pub, "not-valid")); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := siCall(s, siAdmin, "POST", id, "cancel", nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := siCall(s, siAdmin, "POST", id, "submit", nil); w.Code != 409 {
		t.Fatal(w.Code)
	}
	id, key := siStart(t, s, "github")
	if key == pub {
		t.Fatal("key reused")
	}
	s.mu.Lock()
	s.entries[id].ExpiresAt = time.Now().Add(-time.Second)
	s.mu.Unlock()
	if w := siCall(s, siAdmin, "GET", id, "", nil); w.Code != 410 {
		t.Fatal(w.Code)
	}
}

func TestSecureInputExactlyOnce(t *testing.T) {
	for _, provider := range []string{"github", "openai"} {
		t.Run(provider, func(t *testing.T) {
			g := &assetGateway{responses: map[string]any{"GET providers/fresh": nil}}
			s := testSecureInputs(t, &gatewayAssets{gateway: g, resources: NewResourceHandler(nil, "default", nil, "", nil).WithOSS(ossfake.NewMemory()), gatewayURL: "http://gateway.test"})
			id, pub := siStart(t, s, provider)
			envelope := siEncrypt(t, id, pub, "private-test-value")
			results := make(chan *httptest.ResponseRecorder, 2)
			for range 2 {
				go func() { results <- siCall(s, siAdmin, "POST", id, "submit", envelope) }()
			}
			ok := 0
			for range 2 {
				w := <-results
				if w.Code == 200 && textField(decodeObject(w.Body.Bytes())["status"]) == "saved" {
					ok++
				} else if w.Code != 409 {
					t.Fatal(w.Code, w.Body)
				}
				if strings.Contains(w.Body.String(), "private-test-value") {
					t.Fatal("secret leaked")
				}
			}
			if ok != 1 || s.entries[id].key != nil {
				t.Fatal("expected one save and no private key")
			}
			w := siCall(s, siManager, "GET", id, "", nil)
			if !strings.Contains(w.Body.String(), "saved") || strings.Contains(w.Body.String(), "private-test-value") {
				t.Fatal(w.Body)
			}
			if provider == "openai" && g.payloads["POST providers/"]["tokens"].([]any)[0] != "private-test-value" {
				t.Fatal("missing model credential")
			}
		})
	}
}

func TestSecureInputRejectsUntrustedRequest(t *testing.T) {
	s := testSecureInputs(t, &gatewayAssets{})
	spec := map[string]string{"name": "fresh", "provider": "github", "recipient": "@alice:test"}
	for _, other := range []auth.CallerIdentity{siAdmin, {Role: auth.RoleWorker}} {
		if w := siCall(s, other, "POST", "", "", spec); w.Code != 403 {
			t.Fatal(w.Code)
		}
	}
	spec["endpoint"] = "https://untrusted.invalid"
	if w := siCall(s, siManager, "POST", "", "", spec); w.Code != 400 {
		t.Fatal(w.Code)
	}
	delete(spec, "endpoint")
	spec["provider"] = "unknown"
	if w := siCall(s, siManager, "POST", "", "", spec); w.Code != 400 {
		t.Fatal(w.Code)
	}
}

func TestSecureInputPreservesExistingConnectionAndHidesFailure(t *testing.T) {
	for _, tc := range []struct {
		status   string
		existing any
		fail     string
	}{
		{"conflict", map[string]string{"name": "fresh"}, ""},
		{"failed", nil, "POST providers/"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			g := &assetGateway{responses: map[string]any{"GET providers/fresh": nil}, fail: tc.fail}
			s := testSecureInputs(t, &gatewayAssets{gateway: g})
			id, pub := siStart(t, s, "openai")
			g.responses["GET providers/fresh"] = tc.existing
			w := siCall(s, siAdmin, "POST", id, "submit", siEncrypt(t, id, pub, "never-in-response"))
			if w.Code != 200 || textField(decodeObject(w.Body.Bytes())["status"]) != tc.status ||
				strings.Contains(w.Body.String(), "never-in-response") || s.entries[id].key != nil {
				t.Fatal(w.Code, w.Body)
			}
			if tc.status == "conflict" && len(g.calls) != 2 {
				t.Fatal(g.calls)
			}
		})
	}
}

func TestSecureInputChecksModelConfigurationBeforeIssuingCard(t *testing.T) {
	g := &assetGateway{responses: map[string]any{"GET providers/existing": map[string]string{"name": "existing"}}}
	s := testSecureInputs(t, &gatewayAssets{gateway: g})
	spec := map[string]string{"recipient": siAdmin.MatrixUserID, "name": "existing", "provider": "qwen", "model": "model-id"}
	w := siCall(s, siManager, "POST", "", "", spec)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "unsupported provider") {
		t.Fatal(w.Code, w.Body)
	}
	spec["provider"], spec["model"] = "bailian", "invalid model"
	w = siCall(s, siManager, "POST", "", "", spec)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "upstream model ID") {
		t.Fatal(w.Code, w.Body)
	}
	spec["model"] = "model-id"
	w = siCall(s, siManager, "POST", "", "", spec)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "connection name already exists") || len(s.entries) != 0 {
		t.Fatal(w.Code, w.Body)
	}
}

func TestSecureInputUpdatesRegisteredMCPAuthentication(t *testing.T) {
	for _, authType := range []string{"bearer", "api-key", "basic"} {
		t.Run(authType, func(t *testing.T) {
			ctx := context.Background()
			assets := &gatewayAssets{gateway: &assetGateway{}, resources: NewResourceHandler(nil, "default", nil, "", nil).WithOSS(ossfake.NewMemory()), gatewayURL: "http://gateway.test"}
			record := managedMCP{
				Name: "internal-docs", Managed: true, UpdatedAt: "initial", Transport: "streaminghttp",
				Connection: mcpConnection{
					Kind: "proxy", BackendURL: "https://docs.example.test/mcp", Transport: "streaminghttp", Timeout: 5000,
					Auth: mcpAuth{Type: authType, Username: "service-user", Name: "X-API-Key", In: "header", Secret: "previous-value"},
				},
				AuthorizedWorkers: []string{"reader"},
			}
			record.Probe.Name, record.Probe.Key = "probe", "probe-key"
			if err := assets.writeMCP(ctx, &record); err != nil {
				t.Fatal(err)
			}
			s := testSecureInputs(t, assets)
			spec := map[string]string{"recipient": siAdmin.MatrixUserID, "name": record.Name, "provider": "mcp"}
			start := func() (string, string) {
				t.Helper()
				w := siCall(s, siManager, "POST", "", "", spec)
				if w.Code != 201 {
					t.Fatalf("create request: %d %s", w.Code, w.Body)
				}
				view := decodeObject(w.Body.Bytes())
				if view["endpoint"] != record.Connection.BackendURL || view["credentialType"] != authType || view["publicKey"] != nil {
					t.Fatal("request did not use the stored MCP target")
				}
				id := textField(view["id"])
				w = siCall(s, siAdmin, "GET", id, "", nil)
				return id, textField(decodeObject(w.Body.Bytes())["publicKey"])
			}
			id, pub := start()
			secret := "rotated-test-credential"
			if authType == "basic" {
				secret = " test 密码 with space "
			}
			staleID, staleKey := start()
			w := siCall(s, siAdmin, "POST", id, "submit", siEncrypt(t, id, pub, secret))
			if w.Code != 200 || decodeObject(w.Body.Bytes())["status"] != "saved" || strings.Contains(w.Body.String(), "rotated-test") {
				t.Fatalf("submit request: %d %s", w.Code, w.Body)
			}
			got, err := assets.readMCP(ctx, record.Name)
			if err != nil || got.Connection.Auth.Secret != secret || got.Connection.BackendURL != record.Connection.BackendURL ||
				got.Connection.Auth.Type != authType || got.Connection.Auth.Username != record.Connection.Auth.Username ||
				got.Connection.Auth.Name != record.Connection.Auth.Name || !contains(got.AuthorizedWorkers, "reader") {
				t.Fatal("credential update changed the registered destination or bindings")
			}
			w = siCall(s, siAdmin, "POST", staleID, "submit", siEncrypt(t, staleID, staleKey, "would-overwrite"))
			if w.Code != 200 || decodeObject(w.Body.Bytes())["status"] != "conflict" {
				t.Fatalf("stale request: %d %s", w.Code, w.Body)
			}
			got, err = assets.readMCP(ctx, record.Name)
			if err != nil || got.Connection.Auth.Secret != secret {
				t.Fatal("stale request overwrote the current credential")
			}
		})
	}
}

func TestSecureInputDisplay(t *testing.T) {
	s := testSecureInputs(t, &gatewayAssets{resources: NewResourceHandler(nil, "default", nil, "", nil).WithOSS(ossfake.NewMemory())})
	spec := map[string]any{"recipient": siAdmin.MatrixUserID, "name": "fresh", "provider": "github"}
	for _, bad := range []map[string]string{
		{"title": strings.Repeat("密", 65)}, {"label": "a\nb"}, {"description": "hidden\u202etext"},
		{"endpoint": "https://elsewhere.invalid"}, {"type": "text"}, {"value": "prefilled"},
	} {
		spec["display"] = bad
		if w := siCall(s, siManager, "POST", "", "", spec); w.Code != 400 {
			t.Errorf("accepted %v: %d", bad, w.Code)
		}
	}
	spec["display"] = map[string]string{"title": "  开启团队协作  ", "description": "用于团队授权", "label": "访问令牌", "placeholder": "粘贴令牌", "submitLabel": "保存授权"}
	w := siCall(s, siManager, "POST", "", "", spec)
	if w.Code != 201 {
		t.Fatal(w.Code, w.Body)
	}
	id := textField(decodeObject(w.Body.Bytes())["id"])
	w = siCall(s, siAdmin, "GET", id, "", nil)
	view := decodeObject(w.Body.Bytes())
	display := object(view["display"])
	if display["title"] != "开启团队协作" || display["label"] != "访问令牌" || display["placeholder"] != "粘贴令牌" || display["submitLabel"] != "保存授权" || display["description"] != "用于团队授权" || view["endpoint"] != "https://api.githubcopilot.com/mcp/" {
		t.Fatal(display)
	}
}
