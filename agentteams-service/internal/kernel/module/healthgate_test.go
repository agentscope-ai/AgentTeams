package module

import (
	"context"
	"testing"
)

type gateFakeModule struct {
	id  string
	bad bool
}

func (f gateFakeModule) ID() string                  { return f.id }
func (f gateFakeModule) Init(context.Context) error  { return nil }
func (f gateFakeModule) Start(context.Context) error { return nil }
func (f gateFakeModule) Stop(context.Context) error  { return nil }
func (f gateFakeModule) Health(context.Context) Health {
	if f.bad {
		return Health{Status: StatusDown, Detail: "down"}
	}
	return Health{Status: StatusOK}
}

func TestHealthGateRegistryModule(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register(gateFakeModule{id: "powercontext"}); err != nil {
		t.Fatal(err)
	}
	gate := HealthGate(reg, nil)
	if err := gate(context.Background(), "powercontext", "1.0.0"); err != nil {
		t.Fatalf("healthy module: %v", err)
	}
	bad := NewRegistry()
	_ = bad.Register(gateFakeModule{id: "powercontext", bad: true})
	if err := HealthGate(bad, nil)(context.Background(), "powercontext", "1.0.0"); err == nil {
		t.Fatal("unhealthy module must fail")
	}
}

func TestHealthGateSupervisedProcess(t *testing.T) {
	called := false
	gate := HealthGate(nil, func(_ context.Context, moduleID string) (bool, string) {
		called = true
		if moduleID == "taskforge" {
			return true, ""
		}
		return false, "unknown module"
	})
	if err := gate(context.Background(), "taskforge", "0.1.0"); err != nil || !called {
		t.Fatalf("probe not honoured: err=%v called=%v", err, called)
	}
	if err := gate(context.Background(), "other", "0.1.0"); err == nil {
		t.Fatal("failing probe must fail")
	}
	// Unknown module without probe passes (kernel-provided files only).
	if err := HealthGate(nil, nil)(context.Background(), "kernel", "1.0.0"); err != nil {
		t.Fatalf("unknown id: %v", err)
	}
}
