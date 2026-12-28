package server

import (
	"context"
	"fmt"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/resourcereader"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ServiceResourceReader is the R3-2 P5 typed read face over the service
// internal /internal/v1/resources/{kind} API. It is an alias of
// resourcereader.Reader so handlers in other packages share the same
// implementation.
type ServiceResourceReader = resourcereader.Reader

// NewServiceResourceReader builds a reader. Callers must supply a
// non-empty service URL and the shared internal token.
func NewServiceResourceReader(serviceURL, token string) *ServiceResourceReader {
	return resourcereader.New(serviceURL, token)
}

// depsResourceReader returns a configured reader for ServerDeps, or nil
// when ServiceURL + InternalToken are not both set.
func depsResourceReader(deps ServerDeps) *ServiceResourceReader {
	if deps.ServiceURL == "" || deps.InternalToken == "" {
		return nil
	}
	return NewServiceResourceReader(deps.ServiceURL, deps.InternalToken)
}

// The get*/list* helpers below read Worker/Team/Human/Manager from the
// service internal face when rh.serviceResourceReader is configured,
// and fall back to the CR client otherwise (KINE=on). When the reader
// is configured, a service error (other than not-found, which maps to
// a NotFound error) is returned rather than falling back to a CR
// client that may not exist under AGENTTEAMS_KINE=off.

func getWorkerVia(svc *ServiceResourceReader, fallback client.Client, ns string, ctx context.Context, name string, into *v1beta1.Worker) error {
	if svc != nil && svc.Configured() {
		found, err := svc.GetWorker(ctx, name, into)
		if err != nil {
			return err
		}
		if !found {
			return notFoundErr("workers", name)
		}
		return nil
	}
	return fallback.Get(ctx, client.ObjectKey{Name: name, Namespace: ns}, into)
}

func getTeamVia(svc *ServiceResourceReader, fallback client.Client, ns string, ctx context.Context, name string, into *v1beta1.Team) error {
	if svc != nil && svc.Configured() {
		found, err := svc.GetTeam(ctx, name, into)
		if err != nil {
			return err
		}
		if !found {
			return notFoundErr("teams", name)
		}
		return nil
	}
	return fallback.Get(ctx, client.ObjectKey{Name: name, Namespace: ns}, into)
}

func getHumanVia(svc *ServiceResourceReader, fallback client.Client, ns string, ctx context.Context, name string, into *v1beta1.Human) error {
	if svc != nil && svc.Configured() {
		found, err := svc.GetHuman(ctx, name, into)
		if err != nil {
			return err
		}
		if !found {
			return notFoundErr("humans", name)
		}
		return nil
	}
	return fallback.Get(ctx, client.ObjectKey{Name: name, Namespace: ns}, into)
}

func getManagerVia(svc *ServiceResourceReader, fallback client.Client, ns string, ctx context.Context, name string, into *v1beta1.Manager) error {
	if svc != nil && svc.Configured() {
		found, err := svc.GetManager(ctx, name, into)
		if err != nil {
			return err
		}
		if !found {
			return notFoundErr("managers", name)
		}
		return nil
	}
	return fallback.Get(ctx, client.ObjectKey{Name: name, Namespace: ns}, into)
}

func listWorkersVia(svc *ServiceResourceReader, fallback client.Client, ns string, ctx context.Context, into *v1beta1.WorkerList) error {
	if svc != nil && svc.Configured() {
		return svc.ListWorkers(ctx, into)
	}
	return fallback.List(ctx, into, client.InNamespace(ns))
}

func listTeamsVia(svc *ServiceResourceReader, fallback client.Client, ns string, ctx context.Context, into *v1beta1.TeamList) error {
	if svc != nil && svc.Configured() {
		return svc.ListTeams(ctx, into)
	}
	return fallback.List(ctx, into, client.InNamespace(ns))
}

func listHumansVia(svc *ServiceResourceReader, fallback client.Client, ns string, ctx context.Context, into *v1beta1.HumanList) error {
	if svc != nil && svc.Configured() {
		return svc.ListHumans(ctx, into)
	}
	return fallback.List(ctx, into, client.InNamespace(ns))
}

func listManagersVia(svc *ServiceResourceReader, fallback client.Client, ns string, ctx context.Context, into *v1beta1.ManagerList) error {
	if svc != nil && svc.Configured() {
		return svc.ListManagers(ctx, into)
	}
	return fallback.List(ctx, into, client.InNamespace(ns))
}

func (h *ResourceHandler) getWorkerCR(ctx context.Context, name string, into *v1beta1.Worker) error {
	return getWorkerVia(h.serviceResourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *ResourceHandler) getTeamCR(ctx context.Context, name string, into *v1beta1.Team) error {
	return getTeamVia(h.serviceResourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *ResourceHandler) getHumanCR(ctx context.Context, name string, into *v1beta1.Human) error {
	return getHumanVia(h.serviceResourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *ResourceHandler) getManagerCR(ctx context.Context, name string, into *v1beta1.Manager) error {
	return getManagerVia(h.serviceResourceReader, h.client, h.namespace, ctx, name, into)
}
func (h *ResourceHandler) listWorkersCR(ctx context.Context, into *v1beta1.WorkerList) error {
	return listWorkersVia(h.serviceResourceReader, h.client, h.namespace, ctx, into)
}
func (h *ResourceHandler) listTeamsCR(ctx context.Context, into *v1beta1.TeamList) error {
	return listTeamsVia(h.serviceResourceReader, h.client, h.namespace, ctx, into)
}
func (h *ResourceHandler) listHumansCR(ctx context.Context, into *v1beta1.HumanList) error {
	return listHumansVia(h.serviceResourceReader, h.client, h.namespace, ctx, into)
}
func (h *ResourceHandler) listManagersCR(ctx context.Context, into *v1beta1.ManagerList) error {
	return listManagersVia(h.serviceResourceReader, h.client, h.namespace, ctx, into)
}

func notFoundErr(kind, name string) error {
	return apierrors.NewNotFound(schema.GroupResource{Group: "agentteams.io", Resource: kind}, name)
}

// serviceFirstReader is a client.Reader that serves Worker/Team/Human/
// Manager Get/List from the service internal face when configured and
// falls back to the supplied CR reader otherwise. Other object types
// (and List calls with selectors the service face does not model)
// always use the fallback. It lets read-only handlers keep their
// `reader.Get/List` shape while surviving AGENTTEAMS_KINE=off.
type serviceFirstReader struct {
	svc      *ServiceResourceReader
	fallback client.Reader
}

func (h *ResourceHandler) serviceFirstReader() client.Reader {
	if h.serviceResourceReader != nil && h.serviceResourceReader.Configured() {
		return &serviceFirstReader{svc: h.serviceResourceReader, fallback: h.referenceReader()}
	}
	return h.referenceReader()
}

func depsServiceFirstReader(deps ServerDeps) client.Reader {
	svc := depsResourceReader(deps)
	fallback := deps.APIReader
	if fallback == nil {
		fallback = deps.Client
	}
	if svc != nil {
		return &serviceFirstReader{svc: svc, fallback: fallback}
	}
	return fallback
}

func (r *serviceFirstReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if r.svc != nil && r.svc.Configured() {
		switch o := obj.(type) {
		case *v1beta1.Worker:
			return getWorkerVia(r.svc, nil, key.Namespace, ctx, key.Name, o)
		case *v1beta1.Team:
			return getTeamVia(r.svc, nil, key.Namespace, ctx, key.Name, o)
		case *v1beta1.Human:
			return getHumanVia(r.svc, nil, key.Namespace, ctx, key.Name, o)
		case *v1beta1.Manager:
			return getManagerVia(r.svc, nil, key.Namespace, ctx, key.Name, o)
		}
	}
	if r.fallback == nil {
		return fmt.Errorf("serviceFirstReader: no fallback reader")
	}
	return r.fallback.Get(ctx, key, obj, opts...)
}

func (r *serviceFirstReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if r.svc != nil && r.svc.Configured() {
		// The service internal list face has no label-selector parameter:
		// a selected List must not return the unfiltered set. Delegate
		// selector-bearing Lists to the fallback CR reader.
		lo := &client.ListOptions{}
		for _, opt := range opts {
			opt.ApplyToList(lo)
		}
		if lo.LabelSelector != nil && !lo.LabelSelector.Empty() {
			goto fallback
		}
		switch o := list.(type) {
		case *v1beta1.WorkerList:
			return r.svc.ListWorkers(ctx, o)
		case *v1beta1.TeamList:
			return r.svc.ListTeams(ctx, o)
		case *v1beta1.HumanList:
			return r.svc.ListHumans(ctx, o)
		case *v1beta1.ManagerList:
			return r.svc.ListManagers(ctx, o)
		}
	}
fallback:
	if r.fallback == nil {
		return fmt.Errorf("serviceFirstReader: no fallback reader")
	}
	return r.fallback.List(ctx, list, opts...)
}
