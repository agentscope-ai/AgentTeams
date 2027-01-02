package grants

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestKubernetesGrantDocument(t *testing.T) {
	ctx := t.Context()
	c := fake.NewClientBuilder().Build()
	a, b := NewKubernetes(c, c, "test", "ctl"), NewKubernetes(c, c, "test", "ctl")
	sub := Worker("original")
	r := CredentialSend(sub, "KEY", "api.example")
	initial, err := a.List(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Set(ctx, r, "@admin:test", initial.Version, true); err != nil {
		t.Fatal(err)
	}
	s, err := b.List(ctx, sub)
	if err != nil || !s.Allows(r) {
		t.Fatal("missing grant", err)
	}
	if err = b.Set(ctx, r, "@other:test", initial.Version, false); !errors.Is(err, ErrConflict) {
		t.Fatal("stale write", err)
	}
	other, err := NewKubernetes(c, c, "test", "ctl2").List(ctx, sub)
	if err != nil || other.Allows(r) {
		t.Fatal("cross-controller grant")
	}
	if err = b.Set(ctx, r, "@admin:test", s.Version, false); err != nil {
		t.Fatal(err)
	}
	if current, err := a.List(ctx, sub); err != nil || current.Allows(r) {
		t.Fatal("revoke failed")
	}
	var doc corev1.Secret
	if err = c.Get(ctx, a.key, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Data["grants.json"] = []byte("{")
	if err = c.Update(ctx, &doc); err != nil {
		t.Fatal(err)
	}
	if _, err = a.List(ctx, sub); err == nil {
		t.Fatal("malformed document ignored")
	}
}
