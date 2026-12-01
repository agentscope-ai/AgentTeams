package credentials

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
)

const AdminPasswordTimeout = 45 * time.Second

var (
	ErrInvalidAdminPassword = errors.New("current administrator password was rejected")
	ErrAdminPasswordBusy    = errors.New("another administrator password change is in progress")
	ErrAdminPasswordPending = errors.New("password change is pending; retry with the same current and new passwords")
)

type AdminPasswordProvider interface {
	VerifyAdminPassword(context.Context, string) error
	ChangeAdminPassword(context.Context, string, string) error
}

// Both the embedded control plane and Helm have a persistent Kubernetes API.
// Keep this Secret separate from the bootstrap Secret managed by Helm.
type AdminPasswordStore struct {
	Secrets  coreclient.SecretInterface
	Name     string
	Initial  string
	Username string
}

func AdminPasswordSecretName(controllerName string) string {
	if controllerName == "" {
		controllerName = "agentteams"
	}
	return controllerName + "-admin-credentials"
}

type adminPasswordState struct {
	Current        string    `json:"current"`
	Username       string    `json:"username"`
	Pending        string    `json:"pending,omitempty"`
	MatrixChanged  bool      `json:"matrixChanged,omitempty"`
	HigressChanged bool      `json:"higressChanged,omitempty"`
	LockUntil      time.Time `json:"lockUntil,omitempty"`
	Revision       string    `json:"revision,omitempty"`
}

func (s *AdminPasswordStore) read(ctx context.Context) (adminPasswordState, *corev1.Secret, error) {
	secret, err := s.Secrets.Get(ctx, s.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return adminPasswordState{Current: s.Initial, Username: s.Username}, nil, nil
	}
	if err != nil {
		return adminPasswordState{}, nil, err
	}
	var state adminPasswordState
	if json.Unmarshal(secret.Data["rotation.json"], &state) != nil || state.Current == "" || state.Username != s.Username {
		return adminPasswordState{}, nil, errors.New("administrator credential is unavailable")
	}
	return state, secret, nil
}

func (s *AdminPasswordStore) save(ctx context.Context, secret *corev1.Secret, state adminPasswordState) (*corev1.Secret, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	if secret == nil {
		return s.Secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: s.Name},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"rotation.json": data},
		}, metav1.CreateOptions{})
	}
	next := secret.DeepCopy()
	next.Data["rotation.json"] = data
	if state.Pending == "" && state.Revision != "" {
		next.Data["password"] = []byte(state.Current)
		next.Data["username"] = []byte(state.Username)
	}
	return s.Secrets.Update(ctx, next, metav1.UpdateOptions{})
}

func (s *AdminPasswordStore) Password(ctx context.Context, provider string) (string, error) {
	state, _, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	switch provider {
	case "matrix":
		if state.MatrixChanged {
			return state.Pending, nil
		}
	case "higress":
		if state.HigressChanged {
			return state.Pending, nil
		}
	}
	return state.Current, nil
}

func (s *AdminPasswordStore) Committed(ctx context.Context) (password, revision string, err error) {
	state, _, err := s.read(ctx)
	return state.Current, state.Revision, err
}

func (s *AdminPasswordStore) MatrixBootstrapPassword(ctx context.Context) (password string, pending bool, err error) {
	state, _, err := s.read(ctx)
	return state.Current, state.Pending != "", err
}

type AdminPasswordRotation struct {
	Store   *AdminPasswordStore
	Matrix  AdminPasswordProvider
	Higress AdminPasswordProvider
}

func (r *AdminPasswordRotation) Pending(ctx context.Context) (bool, error) {
	state, _, err := r.Store.read(ctx)
	return state.Pending != "", err
}

func (r *AdminPasswordRotation) Rotate(ctx context.Context, old, next string) error {
	state, secret, err := r.Store.read(ctx)
	if err != nil {
		return err
	}
	retrying := state.Pending != ""
	if retrying {
		if time.Now().Before(state.LockUntil) {
			return ErrAdminPasswordBusy
		}
		if !samePassword(state.Current, old) || !samePassword(state.Pending, next) {
			return ErrAdminPasswordPending
		}
	} else {
		if state.Revision != "" && samePassword(state.Current, next) {
			return nil
		}
		for _, provider := range []AdminPasswordProvider{r.Matrix, r.Higress} {
			if err := provider.VerifyAdminPassword(ctx, old); err != nil {
				return err
			}
		}
		state.Current, state.Pending = old, next
	}

	// Acquire the Secret revision before touching either external account.
	state.LockUntil = time.Now().Add(AdminPasswordTimeout + 10*time.Second)
	secret, err = r.Store.save(ctx, secret, state)
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		return ErrAdminPasswordBusy
	}
	if err != nil {
		return err
	}
	defer func() {
		if secret != nil {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			state.LockUntil = time.Time{}
			_, _ = r.Store.save(releaseCtx, secret, state)
		}
	}()

	for _, step := range []struct {
		name     string
		provider AdminPasswordProvider
		changed  *bool
	}{
		{"Matrix", r.Matrix, &state.MatrixChanged},
		{"Higress", r.Higress, &state.HigressChanged},
	} {
		if *step.changed {
			continue
		}
		// A timed-out provider may already have applied the previous request.
		if !retrying || step.provider.VerifyAdminPassword(ctx, next) != nil {
			if err := step.provider.ChangeAdminPassword(ctx, old, next); err != nil {
				return fmt.Errorf("%s: %w", step.name, ErrAdminPasswordPending)
			}
			if err := step.provider.VerifyAdminPassword(ctx, next); err != nil {
				return fmt.Errorf("%s: %w", step.name, ErrAdminPasswordPending)
			}
		}
		*step.changed = true
		saved, err := r.Store.save(ctx, secret, state)
		if err != nil {
			return ErrAdminPasswordPending
		}
		secret = saved
	}

	finished := adminPasswordState{Current: next, Username: state.Username, Revision: uuid.NewString()}
	if _, err := r.Store.save(ctx, secret, finished); err != nil {
		return ErrAdminPasswordPending
	}
	secret = nil
	return nil
}

func samePassword(left, right string) bool {
	return subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}
