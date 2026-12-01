package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentials"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Only an operator inside the embedded Controller container can use this
// command. It lets the installer refresh its local configuration during upgrade.
func printLocalAdminPassword(ctx context.Context, cfg *config.Config) error {
	if cfg.KubeMode != "embedded" {
		return errors.New("requires the local embedded control plane")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client, err := kubernetes.NewForConfig(&rest.Config{
		Host:            "https://127.0.0.1:6443",
		BearerTokenFile: filepath.Join(cfg.DataDir, "admin-token"),
		TLSClientConfig: rest.TLSClientConfig{CAFile: filepath.Join(cfg.DataDir, "pki", "ca.crt")},
	})
	if err != nil {
		return err
	}
	store := credentials.AdminPasswordStore{
		Secrets:  client.CoreV1().Secrets(cfg.Namespace()),
		Name:     credentials.AdminPasswordSecretName(cfg.ControllerName),
		Username: cfg.MatrixAdminUser,
	}
	password, revision, err := store.Committed(ctx)
	if err != nil {
		return err
	}
	if revision == "" {
		return errors.New("no completed password change")
	}
	_, err = fmt.Fprintln(os.Stdout, password)
	return err
}
