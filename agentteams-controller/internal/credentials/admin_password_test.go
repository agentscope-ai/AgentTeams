package credentials

import (
	"context"
	"errors"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

type passwordProvider struct {
	password string
	fail     bool
	changes  int
	probes   int
	probeErr error
}

func (p *passwordProvider) VerifyAdminPassword(_ context.Context, password string) error {
	p.probes++
	if p.probeErr != nil {
		return p.probeErr
	}
	if password != p.password {
		return ErrInvalidAdminPassword
	}
	return nil
}

func (p *passwordProvider) ChangeAdminPassword(_ context.Context, old, next string) error {
	if old != p.password || p.fail {
		return errors.New("provider error")
	}
	p.password = next
	p.changes++
	return nil
}

func TestRotationDoesNotOpenExtraMatrixSessions(t *testing.T) {
	ctx := t.Context()
	store := &AdminPasswordStore{Secrets: fake.NewSimpleClientset().CoreV1().Secrets("default"), Name: "admin-credentials", Initial: "old-password"}
	matrix := &passwordProvider{password: "old-password"}
	higress := &passwordProvider{password: "old-password"}
	rotation := &AdminPasswordRotation{Store: store, Matrix: matrix, Higress: higress}
	if err := rotation.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	matrix.probes = 0
	if err := rotation.Rotate(ctx, "old-password", "new-password"); err != nil {
		t.Fatal(err)
	}
	if matrix.probes != 0 || matrix.changes != 1 || higress.password != "new-password" {
		t.Fatalf("Matrix probes=%d changes=%d, expected a single authenticated change", matrix.probes, matrix.changes)
	}
}

func TestRotationResumesAfterMatrixResponseLost(t *testing.T) {
	ctx := t.Context()
	store := &AdminPasswordStore{Secrets: fake.NewSimpleClientset().CoreV1().Secrets("default"), Name: "admin-credentials"}
	if _, err := store.save(ctx, nil, adminPasswordState{Current: "old-password", Pending: "new-password"}); err != nil {
		t.Fatal(err)
	}
	matrix := &passwordProvider{password: "new-password", probeErr: errors.New("HTTP 429")}
	higress := &passwordProvider{password: "old-password"}
	rotation := &AdminPasswordRotation{Store: store, Matrix: matrix, Higress: higress}
	if err := rotation.Rotate(ctx, "old-password", "new-password"); !errors.Is(err, ErrAdminPasswordPending) {
		t.Fatalf("expected recoverable rate limit, got %v", err)
	}
	if matrix.changes != 0 || higress.changes != 0 {
		t.Fatal("a rate limit must not trigger another password change")
	}
	matrix.probeErr = nil
	if err := rotation.Rotate(ctx, "old-password", "new-password"); err != nil {
		t.Fatal(err)
	}
	if matrix.changes != 0 || higress.changes != 1 {
		t.Fatal("retry should change only the outstanding Higress password")
	}
}

func TestAdminPasswordRotationResumesAfterPartialFailure(t *testing.T) {
	ctx := t.Context()
	store := &AdminPasswordStore{Secrets: fake.NewSimpleClientset().CoreV1().Secrets("default"), Name: "rotated-password", Initial: "old-password"}
	matrix := &passwordProvider{password: "old-password"}
	higress := &passwordProvider{password: "old-password", fail: true}
	rotation := &AdminPasswordRotation{Store: store, Matrix: matrix, Higress: higress}

	if err := rotation.Rotate(ctx, "wrong-password", "new-password"); !errors.Is(err, ErrInvalidAdminPassword) || matrix.changes != 0 {
		t.Fatalf("wrong password should fail before changes: %v", err)
	}
	if err := rotation.Rotate(ctx, "old-password", "new-password"); !errors.Is(err, ErrAdminPasswordPending) {
		t.Fatalf("want recoverable partial failure, got %v", err)
	}
	if got, _ := store.Password(ctx, "matrix"); got != "new-password" {
		t.Fatal("Matrix runtime credential did not follow its completed step")
	}
	if got, _ := store.Password(ctx, "higress"); got != "old-password" {
		t.Fatal("Higress runtime credential moved before its change")
	}
	higress.fail = false
	if err := rotation.Rotate(ctx, "old-password", "new-password"); err != nil {
		t.Fatal(err)
	}
	if matrix.changes != 1 || higress.changes != 1 {
		t.Fatalf("provider changes: Matrix %d, Higress %d", matrix.changes, higress.changes)
	}
	state, _, err := store.read(ctx)
	if err != nil || state.Current != "new-password" || state.Pending != "" || state.Revision == "" {
		t.Fatal("final credential was not committed")
	}
	if err := rotation.Rotate(ctx, "old-password", "new-password"); err != nil {
		t.Fatalf("retry of completed operation: %v", err)
	}
}

func TestAdminPasswordInitializeImportsOnlyVerifiedCredentials(t *testing.T) {
	ctx := t.Context()
	store := &AdminPasswordStore{Secrets: fake.NewSimpleClientset().CoreV1().Secrets("default"), Name: "admin-credentials", Initial: "legacy-password", Username: "admin"}
	matrix := &passwordProvider{password: "legacy-password"}
	higress := &passwordProvider{password: "different-password"}
	rotation := &AdminPasswordRotation{Store: store, Matrix: matrix, Higress: higress}
	if err := rotation.Initialize(ctx); !errors.Is(err, ErrInvalidAdminPassword) {
		t.Fatalf("invalid bootstrap migration: %v", err)
	}
	if _, err := store.PersistedPassword(ctx); err == nil || matrix.changes != 0 || higress.changes != 0 {
		t.Fatal("unverified credential was persisted or a provider password was modified")
	}
	higress.password = "legacy-password"
	if err := rotation.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if password, err := store.PersistedPassword(ctx); err != nil || password != "legacy-password" {
		t.Fatalf("verified legacy credential missing: %v", err)
	}
	if err := rotation.Rotate(ctx, "legacy-password", "rotated-password"); err != nil {
		t.Fatal(err)
	}
	store.Initial = "stale-installer-password"
	if err := rotation.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if password, err := store.PersistedPassword(ctx); err != nil || password != "rotated-password" {
		t.Fatalf("upgrade did not preserve the rotated password: %v", err)
	}
}
