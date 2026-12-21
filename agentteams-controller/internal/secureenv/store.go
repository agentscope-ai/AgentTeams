// Package secureenv keeps private input out of Worker.spec.env and CRUD responses.
package secureenv

import (
	"context"
	"errors"
	"regexp"
	"strings"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var variable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var revision = regexp.MustCompile(`^[0-9a-f]{32}$`)

func Allowed(name string) bool {
	if !variable.MatchString(name) {
		return false
	}
	key := strings.ToUpper(name)
	switch key {
	case "PATH", "HOME", "SHELL", "USER", "PWD", "ENV", "BASH_ENV", "IFS", "NODE_OPTIONS", "NODE_PATH", "PYTHONPATH", "PYTHONHOME", "RUBYOPT", "PERL5OPT", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "GIT_SSH_COMMAND", "NPM_CONFIG_REGISTRY":
		return false
	}
	for _, p := range []string{"AGENTTEAMS_", "HICLAW_", "OPENCLAW_", "KUBERNETES_", "LD_", "DYLD_", "BASH_FUNC_", "GIT_CONFIG_"} {
		if strings.HasPrefix(key, p) {
			return false
		}
	}
	return true
}

func Name(rev string) string { return "agent-env-" + rev }

func Read(ctx context.Context, reader client.Reader, ns, name string, uid types.UID, rev string) (*corev1.Secret, error) {
	if rev == "" {
		return nil, nil
	}
	if reader == nil || uid == "" || !revision.MatchString(rev) {
		return nil, errors.New("invalid Agent environment reference")
	}
	var s corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: Name(rev)}, &s); err != nil {
		return nil, err
	}
	owner := metav1.GetControllerOf(&s)
	if owner == nil || owner.UID != uid || owner.Name != name || owner.Kind != "Worker" || owner.APIVersion != v1.SchemeGroupVersion.String() || s.Immutable == nil || !*s.Immutable || len(s.Data) == 0 {
		return nil, errors.New("invalid Agent environment owner")
	}
	for k := range s.Data {
		if !Allowed(k) {
			return nil, errors.New("invalid Agent environment variable")
		}
	}
	return &s, nil
}

func New(w *v1.Worker, rev string, values map[string][]byte) *corev1.Secret {
	immutable := true
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: Name(rev), Namespace: w.Namespace,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: v1.SchemeGroupVersion.String(), Kind: "Worker", Name: w.Name, UID: w.UID, Controller: &immutable}}},
		Type: corev1.SecretTypeOpaque, Immutable: &immutable, Data: values}
}
