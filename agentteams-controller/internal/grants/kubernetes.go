package grants

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Kubernetes keeps the same grants.json document independent of Worker CRDs.
// Never mount this object in agent Pods. ResourceVersion guards concurrent
// updates including when different controller processes overlap on upgrade.
type Kubernetes struct {
	reader client.Reader
	writer client.Writer
	key    client.ObjectKey
}

const grantType corev1.SecretType = "agentteams.io/authorization"

func NewKubernetes(reader client.Reader, writer client.Writer, namespace, controller string) *Kubernetes {
	if controller == "" {
		controller = "agentteams-controller"
	}
	return &Kubernetes{reader, writer, client.ObjectKey{Namespace: namespace, Name: controller + "-authorization"}}
}

func (k *Kubernetes) read(ctx context.Context) (document, *corev1.Secret, error) {
	s := &corev1.Secret{}
	err := k.reader.Get(ctx, k.key, s)
	if apierrors.IsNotFound(err) {
		s.Name, s.Namespace, s.Type = k.key.Name, k.key.Namespace, grantType
		return document{1, Snapshot{Version: "empty"}}, s, nil
	}
	if err != nil {
		return document{}, nil, err
	}
	if s.Type != grantType || s.DeletionTimestamp != nil || s.ResourceVersion == "" {
		return document{}, nil, errors.New("invalid authorization object")
	}
	d, err := decodeDocument(bytes.NewReader(s.Data["grants.json"]))
	return d, s, err
}

func (k *Kubernetes) List(ctx context.Context, sub Ref) (Snapshot, error) {
	d, _, err := k.read(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	return d.list(sub), nil
}

func (k *Kubernetes) Set(ctx context.Context, r Relation, actor, expected string, allow bool) error {
	d, s, err := k.read(ctx)
	if err != nil {
		return err
	}
	if err = d.set(r, actor, expected, allow); err != nil {
		return err
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if s.Data == nil {
		s.Data = map[string][]byte{}
	}
	s.Data["grants.json"] = raw
	if s.ResourceVersion == "" {
		err = k.writer.Create(ctx, s)
	} else {
		err = k.writer.Update(ctx, s)
	}
	if apierrors.IsAlreadyExists(err) || apierrors.IsConflict(err) {
		return ErrConflict
	}
	return err
}
