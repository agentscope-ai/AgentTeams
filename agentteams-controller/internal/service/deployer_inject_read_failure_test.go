package service

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

// injectReadFailure wraps the in-memory OSS store with a GetObject that
// always fails, to exercise the read-error paths of the Inject* helpers
// (P0-1/P0-2: a swallowed read error followed by an unconditional PutObject
// destroys the agent config when the store has a transient fault).
type injectReadFailure struct {
	*ossfake.Memory
	err error
}

func (s *injectReadFailure) GetObject(context.Context, string) ([]byte, error) {
	return nil, s.err
}

// TestInjectHeartbeatConfigDoesNotPublishAfterReadFailure pins P0-1: a
// transient storage fault while reading the leader openclaw.json must
// surface as an error (so the team reconcile retries) instead of writing a
// heartbeat-only file that drops the LLM provider/key/model configuration.
func TestInjectHeartbeatConfigDoesNotPublishAfterReadFailure(t *testing.T) {
	ctx := context.Background()
	const key = "agents/leader/openclaw.json"
	const full = `{"provider":{"key":"sk-secret"},"model":"qwen3.6","heartbeat":{"enabled":false}}`
	for _, missing := range []bool{false, true} {
		name := "transient-read-failure-with-existing-config"
		if missing {
			name = "not-provisioned-yet"
		}
		t.Run(name, func(t *testing.T) {
			store := ossfake.NewMemory()
			readErr := errors.New("storage read failed")
			if missing {
				readErr = os.ErrNotExist
			} else if err := store.PutObject(ctx, key, []byte(full)); err != nil {
				t.Fatal(err)
			}
			d := NewDeployer(DeployerConfig{OSS: &injectReadFailure{Memory: store, err: readErr}})
			err := d.InjectHeartbeatConfig(ctx, InjectHeartbeatRequest{
				WorkerName: "leader", Runtime: "qwenpaw", Enabled: true, Every: "30m",
			})
			if missing {
				// A not-yet-provisioned leader has no openclaw.json: the
				// helper must create the heartbeat-only file, exactly as
				// before the read-error fix.
				if err != nil {
					t.Fatalf("error=%v, want success for a not-yet-provisioned leader", err)
				}
				data, err := store.GetObject(ctx, key)
				if err != nil {
					t.Fatalf("object not created after first heartbeat injection: %v", err)
				} else if !containsHeartbeat(data) {
					t.Fatalf("created file missing heartbeat section: %s", data)
				}
				return
			}
			if !errors.Is(err, readErr) {
				t.Fatalf("error=%v, want the original storage error %v to surface", err, readErr)
			}
			data, err := store.GetObject(ctx, key)
			if err != nil || string(data) != full {
				t.Fatalf("overwrote unread config after read failure: %q, error=%v", data, err)
			}
		})
	}
}

// TestInjectWorkerCoordinationDoesNotPublishAfterReadFailure pins P0-2: a
// transient storage fault while reading the worker AGENTS.md must surface
// as an error instead of replacing the whole system prompt with a
// coordination-only document.
func TestInjectWorkerCoordinationDoesNotPublishAfterReadFailure(t *testing.T) {
	ctx := context.Background()
	const key = "agents/worker/AGENTS.md"
	const full = "You are the worker. Follow the team plan.\n"
	for _, missing := range []bool{false, true} {
		name := "transient-read-failure-with-existing-config"
		if missing {
			name = "not-provisioned-yet"
		}
		t.Run(name, func(t *testing.T) {
			store := ossfake.NewMemory()
			readErr := errors.New("storage read failed")
			if missing {
				readErr = os.ErrNotExist
			} else if err := store.PutObject(ctx, key, []byte(full)); err != nil {
				t.Fatal(err)
			}
			d := NewDeployer(DeployerConfig{OSS: &injectReadFailure{Memory: store, err: readErr}})
			err := d.InjectWorkerCoordination(ctx, WorkerCoordinationRequest{
				WorkerName: "worker", TeamName: "team", TeamLeaderName: "leader",
			})
			if missing {
				// A not-yet-provisioned worker has no AGENTS.md yet: the
				// helper must still create the coordination document.
				if err != nil {
					t.Fatalf("error=%v, want success for a not-yet-provisioned worker", err)
				}
				data, err := store.GetObject(ctx, key)
				if err != nil {
					t.Fatalf("object not created after first coordination injection: %v", err)
				} else if len(data) == 0 {
					t.Fatal("created AGENTS.md is empty")
				}
				return
			}
			if !errors.Is(err, readErr) {
				t.Fatalf("error=%v, want the original storage error %v to surface", err, readErr)
			}
			data, err := store.GetObject(ctx, key)
			if err != nil || string(data) != full {
				t.Fatalf("overwrote unread AGENTS.md after read failure: %q, error=%v", data, err)
			}
		})
	}
}

func containsHeartbeat(data []byte) bool {
	for _, probe := range []string{"heartbeat", "enabled"} {
		found := false
		for i := 0; i+len(probe) <= len(data); i++ {
			if string(data[i:i+len(probe)]) == probe {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
