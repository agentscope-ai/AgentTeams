package server

import (
	"context"
	"errors"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func nativeInput(provider string) bool {
	return provider == "antigravity-manager" || provider == "antigravity-worker"
}

type nativeDestination struct{ container, uid string }

func (s *secureInputs) nativeTarget(ctx context.Context, spec secureInputSpec) (inputBinding, nativeDestination, error) {
	key := client.ObjectKey{Namespace: s.namespace, Name: spec.Name}
	var dest nativeDestination
	var runtime string
	var obj client.Object
	if spec.Provider == "antigravity-manager" {
		var m v1.Manager
		obj = &m
		if err := s.reader.Get(ctx, key, obj); err != nil {
			return inputBinding{}, dest, err
		}
		runtime = backend.ResolveRuntime(m.Spec.Runtime, s.assets.resources.defaultManagerRuntime)
		dest.container = s.prefix.ManagerPodName(m.Name)
	} else {
		var w v1.Worker
		obj = &w
		if err := s.reader.Get(ctx, key, obj); err != nil {
			return inputBinding{}, dest, err
		}
		runtime = backend.ResolveRuntime(w.Spec.Runtime, s.assets.resources.defaultWorkerRuntime)
		dest.container = s.prefix.WorkerNamePrefix() + w.Name
	}
	dest.uid = string(obj.GetUID())
	if runtime != backend.RuntimeAntigravity || dest.uid == "" || obj.GetDeletionTimestamp() != nil {
		return inputBinding{}, dest, errors.New("not an active Antigravity member")
	}
	endpoint := "native://" + spec.Provider + "/" + spec.Name
	return bindTarget(endpoint, []any{dest.uid, dest.container, obj.GetGeneration()}), dest, nil
}

func (s *secureInputs) nativeAction(ctx context.Context, req *secureInput, action, code string) (backend.LoginResult, error) {
	binding, dest, err := s.nativeTarget(ctx, req.secureInputSpec)
	if err != nil || binding != req.binding || s.assets.resources.backend == nil {
		return backend.LoginResult{}, errors.New("native target unavailable")
	}
	b, err := s.assets.resources.backend.GetWorkerBackend(ctx, "docker")
	if err != nil {
		return backend.LoginResult{}, err
	}
	docker, ok := b.(*backend.DockerBackend)
	if !ok {
		return backend.LoginResult{}, errors.New("native login requires Docker")
	}
	return docker.NativeLogin(ctx, dest.container, dest.uid, action, req.ID, code)
}
