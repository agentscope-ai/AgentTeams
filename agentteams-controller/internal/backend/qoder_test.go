package backend

import (
	"context"
	"strings"
	"testing"
)

func TestQoderGatewayRejectedBeforeBackendIO(t *testing.T) {
	for _, req := range []CreateRequest{
		{Name: "test", Runtime: RuntimeQoder},
		{Name: "test", Runtime: RuntimeQoder, Image: "explicit:local"},
		{Name: "test", RuntimeFallback: RuntimeQoder, Image: "explicit:local"},
	} {
		for name, create := range map[string]func(context.Context, CreateRequest) (*WorkerResult, error){
			"docker": (&DockerBackend{}).Create, "kubernetes": (&K8sBackend{}).Create, "sandbox": (&SandboxBackend{}).Create,
		} {
			_, err := create(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), RuntimeQoderSubscription) {
				t.Fatalf("%s accepted gateway runtime or failed too late: %v", name, err)
			}
		}
	}
}
