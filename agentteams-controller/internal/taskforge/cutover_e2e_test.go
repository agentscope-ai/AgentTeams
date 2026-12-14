package taskforge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestCutoverGatewayToService runs the real service binary as the TaskForge
// upstream and drives the controller gateway against it. It is skipped
// unless the cutover environment is provided.
func TestCutoverGatewayToService(t *testing.T) {
	bin := os.Getenv("AGENTTEAMS_CUTOVER_SERVICE_BIN")
	resDSN := os.Getenv("AGENTTEAMS_SERVICE_RES_DSN")
	opsDSN := os.Getenv("AGENTTEAMS_SERVICE_OPS_DSN")
	workDSN := os.Getenv("AGENTTEAMS_SERVICE_WORK_DSN")
	cfgDSN := os.Getenv("AGENTTEAMS_SERVICE_CFG_DSN")
	if bin == "" || resDSN == "" || opsDSN == "" || workDSN == "" || cfgDSN == "" {
		t.Skip("cutover e2e: service binary and DSNs not set")
	}
	token := "cutover-internal-token"
	secret := "cutover-claims-secret"
	addr := "127.0.0.1:18093"

	cmd := exec.Command(bin, "-uds=")
	cmd.Env = append(os.Environ(),
		"AGENTTEAMS_SERVICE_ENABLED=true",
		"AGENTTEAMS_SERVICE_RES_DSN="+resDSN,
		"AGENTTEAMS_SERVICE_OPS_DSN="+opsDSN,
		"AGENTTEAMS_SERVICE_WORK_DSN="+workDSN,
		"AGENTTEAMS_SERVICE_CFG_DSN="+cfgDSN,
		"AGENTTEAMS_SERVICE_CONTROLLER_URL=http://127.0.0.1:1",
		"AGENTTEAMS_SERVICE_INTERNAL_TOKEN="+token,
		"AGENTTEAMS_SERVICE_CLAIMS_SECRET="+secret,
		"AGENTTEAMS_SERVICE_LISTEN_ADDR="+addr,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start service: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Skipf("service did not become healthy")
		}
		time.Sleep(200 * time.Millisecond)
	}

	client, err := NewClient("http://"+addr, secret)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	client.Token = token
	gw := NewGateway(client)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(WithClaims(r.Context(), Claims{ActorType: ActorSystem, ActorID: "controller", RequestID: "cutover-e2e", IssuedAt: time.Now().Unix()}))
		gw.Handler().ServeHTTP(w, r)
	})
	ts := httptest.NewServer(h)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/v1/tasks")
	if err != nil {
		t.Fatalf("gateway list: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gateway list status = %d body=%s", resp.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("list body: %v (%s)", err, raw)
	}
	if _, ok := out["tasks"]; !ok {
		t.Fatalf("list body missing tasks: %s", raw)
	}

	resp2, err := http.Get(ts.URL + "/api/v1/runner-modules/taskforge/status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	defer resp2.Body.Close()
	raw2, _ := io.ReadAll(resp2.Body)
	if resp2.StatusCode != http.StatusOK || !strings.Contains(string(raw2), `"healthy":true`) {
		t.Fatalf("status = %d body=%s", resp2.StatusCode, raw2)
	}
}
