package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/accessresolver"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/apiserver"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/audit"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/backend"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/config"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/controller"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credentials"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/credprovider"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/executor"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/initializer"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	agentteamsmetrics "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/metrics"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/promptsigner"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/reconcile"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/remoteclient"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/resourcereader"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/server"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/service"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/skillscan"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/store"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskforge"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/watcher"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// App is the top-level application container. It centralizes dependency
// construction, wiring, and lifecycle management so that main.go stays minimal.
type App struct {
	cfg *config.Config
	mgr ctrl.Manager

	httpServer *server.HTTPServer

	// wg tracks all background goroutines launched from Start so Stop can
	// wait for them to drain before returning.
	wg sync.WaitGroup

	// --- Build-time intermediates (populated during init*, consumed by later init* steps) ---
	scheme    *runtime.Scheme
	restCfg   *rest.Config
	k8sClient kubernetes.Interface
	authMw    *authpkg.Middleware
	authCache interface{ InvalidateCache() }
	namespace string
	// externalAgentStore is the shared R3 ExternalAgent persistence/scope
	// backend (CR or service), consumed by the authenticator, the /api/v1
	// handlers, the project-room invite syncer and the internal export.
	externalAgentStore authpkg.ExternalAgentStore

	// Executors
	shell    *executor.Shell
	packages *executor.PackageResolver

	// STS (optional, only when the credential-provider sidecar is configured)
	stsService *credentials.STSService

	// Credential provider sidecar client (nil when not configured)
	credProvider credprovider.Client

	// Infrastructure clients
	matrix   matrix.Client
	gateway  gateway.Client
	oss      oss.StorageClient
	ossAdmin oss.StorageAdminClient
	agentGen *agentconfig.Generator
	registry *backend.Registry

	adminPasswords *credentials.AdminPasswordStore
	createdAdmin   atomic.Bool
	matrixConfig   matrix.Config

	// Remote-cluster k8s client cache. Non-nil only when the credential
	// provider sidecar is configured; consumed by the K8s worker backend
	// to route operations against Workers/Managers deployed to remote
	// clusters and refreshed by a background maintenance loop.
	remoteClientCache *remoteclient.Cache

	// Service layer
	provisioner *service.Provisioner
	deployer    *service.Deployer
	// skillScanner is shared by the skill upload endpoint (scan ①,
	// best-effort) and the assign-time materialization (scan ②, mandatory)
	// so both hit the same content-hash cache.
	skillScanner  *skillscan.Client
	envBuilder    *service.WorkerEnvBuilder
	managerConfig *service.ManagerConfigStore
}

// New constructs the entire application dependency graph and wires everything
// together. It does NOT start any long-running goroutines — call Start for that.
func New(ctx context.Context, cfg *config.Config) (*App, error) {
	a := &App{cfg: cfg, namespace: cfg.Namespace()}

	steps := []struct {
		name string
		fn   func(context.Context) error
	}{
		{"scheme", a.initScheme},
		// controller-manager must be initialized before backends so that
		// initBackends can construct the remote-client cache with
		// mgr.GetClient() (only used by the maintenance loop, not yet at
		// construction time).
		{"controller-manager", a.initControllerManager},
		{"infra-clients", a.initInfraClients},
		{"backends", a.initBackends},
		{"field-indexers", a.initFieldIndexers},
		{"auth", a.initAuth},
		{"service-layer", a.initServiceLayer},
		{"reconcilers", a.initReconcilers},
		{"http-server", a.initHTTPServer},
	}

	for _, s := range steps {
		if err := s.fn(ctx); err != nil {
			return nil, fmt.Errorf("%s: %w", s.name, err)
		}
	}

	return a, nil
}

// Start runs the HTTP server and controller manager. Blocks until ctx is cancelled.
// Call Stop afterwards to drain background goroutines and shut the HTTP server
// down gracefully.
func (a *App) Start(ctx context.Context) error {
	logger := ctrl.Log.WithName("app")

	// Log AppService configuration at startup so operators can see
	// auto-generated tokens for registration with the homeserver.
	if a.cfg.MatrixAppServiceEnabled {
		fields := []interface{}{
			"id", a.cfg.MatrixAppServiceID,
			"sender", a.cfg.MatrixAppServiceSenderLocalpart,
		}
		if a.cfg.MatrixAppServiceASTokenAutoGenerated {
			fields = append(fields, "as_token", a.cfg.MatrixAppServiceASToken, "as_token_auto_generated", true)
		} else {
			fields = append(fields, "as_token_source", "env")
		}
		if a.cfg.MatrixAppServiceHSTokenAutoGenerated {
			fields = append(fields, "hs_token", a.cfg.MatrixAppServiceHSToken, "hs_token_auto_generated", true)
		} else {
			fields = append(fields, "hs_token_source", "env")
		}
		logger.Info("Matrix AppService mode enabled", fields...)
	}

	a.wg.Go(func() {
		if err := a.httpServer.Start(); err != nil {
			logger.Error(err, "HTTP server failed")
		}
	})

	// Launch the remote-client cache maintenance loop. StartMaintenanceLoop
	// internally spawns its own goroutine and returns immediately; it
	// runs until ctx is cancelled.
	if a.remoteClientCache != nil {
		a.remoteClientCache.StartMaintenanceLoop(ctx)
	}

	// Run cluster initialization only after this instance becomes the leader.
	// In embedded mode (no leader election) Elected() closes immediately.
	if a.mgr != nil {
		a.wg.Go(func() {
			<-a.mgr.Elected()
			logger.Info("elected as leader, running cluster initialization")

			adminPassword := a.cfg.MatrixAdminPassword
			adminPasswordPending := false
			if a.adminPasswords != nil {
				var err error
				adminPassword, adminPasswordPending, err = a.adminPasswords.MatrixBootstrapPassword(ctx)
				if err != nil {
					logger.Error(err, "cannot read administrator credential for cluster initialization")
					return
				}
			}
			init := &initializer.Initializer{
				Client:  a.mgr.GetClient(),
				OSS:     a.oss,
				Matrix:  a.matrix,
				Gateway: a.gateway,
				RestCfg: a.restCfg,
				Config: initializer.Config{
					ManagerEnabled:             a.cfg.ManagerEnabled,
					ManagerModel:               a.cfg.ManagerModel,
					ManagerRuntime:             a.cfg.ManagerRuntime,
					ManagerImage:               a.cfg.ManagerImage,
					ManagerResources:           a.cfg.ManagerSpecResources,
					AdminUser:                  a.cfg.MatrixAdminUser,
					AdminPassword:              adminPassword,
					AdminPasswordPending:       adminPasswordPending,
					Namespace:                  a.namespace,
					IsEmbedded:                 a.cfg.KubeMode == "embedded",
					AgentFSDir:                 a.cfg.AgentFSDir(),
					GatewayProvider:            a.cfg.GatewayProvider,
					StorageProvider:            a.cfg.StorageProvider,
					LLMProvider:                a.cfg.LLMProvider,
					LLMAPIKey:                  a.cfg.LLMAPIKey,
					OpenAIBaseURL:              a.cfg.OpenAIBaseURL,
					AIStreamIdleTimeoutSeconds: a.cfg.AIStreamIdleTimeoutSeconds,
					TuwunelURL:                 a.cfg.MatrixServerURL,
					ElementWebURL:              a.cfg.ElementWebURL,
					UnifiedEntryEnabled:        a.cfg.UnifiedEntryEnabled,
					EntryInternalURL:           a.cfg.EntryInternalURL,
					EntryExternalURL:           a.cfg.EntryExternalURL,
					ServiceURL:                 a.cfg.ServiceURL,
					ControllerURL:              a.cfg.ControllerURL,
					DashboardURL:               a.cfg.DashboardURL,
					ControllerName:             a.cfg.ControllerName,
					AppServiceEnabled:          a.cfg.MatrixAppServiceEnabled,
					AppServiceID:               a.cfg.MatrixAppServiceID,
					AppServiceToken:            a.cfg.MatrixAppServiceASToken,
					AppServiceHSToken:          a.cfg.MatrixAppServiceHSToken,
					AppServiceSenderLocalpart:  a.cfg.MatrixAppServiceSenderLocalpart,
					AppServicePushURL:          a.cfg.MatrixAppServicePushURL,
					MatrixDomain:               a.cfg.MatrixDomain,
				},
			}
			if rotation := a.adminPasswordRotation(); rotation != nil {
				init.Config.OnAdminCreated = func() { a.createdAdmin.Store(true) }
				init.Config.PersistAdminPassword = func(ctx context.Context) error {
					err := rotation.Initialize(ctx)
					if err == nil {
						a.createdAdmin.Store(false)
					}
					return err
				}
			}
			if err := init.Run(ctx); err != nil {
				logger.Error(err, "cluster initialization failed (non-fatal, continuing)")
			}
			// The installer starts Dashboard after the Manager. Don't block either
			// bootstrap on DNS or route propagation for the unified entry.
			a.wg.Go(func() { init.ReconcileUnifiedEntryRoutes(ctx) })

			// When switching from AppService mode to managerConfig password mode,
			// automatically backfill passwords for workers/managers that were
			// created without passwords in AS mode. This enables seamless
			// rollback without manual intervention.
			if !a.cfg.MatrixAppServiceEnabled {
				// ManagerConfig mode: backfill passwords for AS-created accounts.
				if err := a.provisioner.BackfillLegacyPasswords(ctx); err != nil {
					logger.Error(err, "managerConfig password backfill had errors (non-fatal)")
				}
			} else {
				// AS mode: clean up stale password files from previous managerConfig mode.
				names, listErr := a.provisioner.CredentialNames(ctx)
				if listErr != nil {
					logger.Error(listErr, "failed to list credentials for password cleanup (non-fatal)")
				} else if len(names) > 0 {
					if err := a.deployer.CleanLegacyPasswordFiles(ctx, names); err != nil {
						logger.Error(err, "managerConfig password cleanup had errors (non-fatal)")
					}
				}
			}

			// Mint a long-lived admin SA token and write it to a known location
			// so the bundled `agt` CLI inside this container can authenticate
			// against the controller's HTTP API out of the box (see Dockerfile
			// ENV AGENTTEAMS_AUTH_TOKEN_FILE / AGENTTEAMS_CONTROLLER_URL). Embedded mode
			// only — incluster controllers typically lack the RBAC to mint
			// arbitrary SA tokens, and operators there have kubectl + their own
			// credentials anyway.
			if a.cfg.KubeMode == "embedded" {
				// R3-2 P3: with the service auth backend (incl. KINE=off) the
				// admin CLI token is an at1. subject token issued by the
				// service identity face, not a K8s SA token.
				var tokenErr error
				if a.cfg.AuthBackend == "service" || (a.cfg.AuthBackend == "auto" && a.restCfg == nil) {
					tokenErr = bootstrapAdminSubjectToken(ctx, a)
				} else {
					tokenErr = bootstrapAdminCLIToken(ctx, a.provisioner)
				}
				if tokenErr != nil {
					logger.Error(tokenErr, "admin CLI token bootstrap failed (non-fatal, in-container `agt` CLI may return 401 until next reconcile)")
				}
			}

			logger.Info("agentteams-controller ready",
				"kubeMode", a.cfg.KubeMode,
				"httpAddr", a.cfg.HTTPAddr,
			)
		})
		return a.mgr.Start(ctx)
	}

	// R3-2 P7: no controller-manager (AGENTTEAMS_KINE=off). The HTTP
	// server and the reconcile driver run as background goroutines;
	// block until ctx is cancelled so Start behaves like the mgr path.
	<-ctx.Done()
	return ctx.Err()
}

// Stop performs a graceful shutdown: the HTTP server stops accepting new
// connections and is given ctx to finish in-flight requests, then we wait
// for every background goroutine launched from Start to exit. Safe to call
// after Start returns. The caller is expected to bound ctx with a timeout.
func (a *App) Stop(ctx context.Context) error {
	logger := ctrl.Log.WithName("app")
	var firstErr error
	if a.httpServer != nil {
		if err := a.httpServer.Shutdown(ctx); err != nil {
			logger.Error(err, "HTTP server shutdown")
			firstErr = err
		}
	}
	a.wg.Wait()
	return firstErr
}

// =========================================================================
// Initialization steps — called sequentially by New()
// =========================================================================

func (a *App) initScheme(_ context.Context) error {
	a.scheme = runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(a.scheme)
	if err := v1beta1.AddToScheme(a.scheme); err != nil {
		return fmt.Errorf("register CRD scheme: %w", err)
	}
	return nil
}

func (a *App) initInfraClients(_ context.Context) error {
	cfg := a.cfg
	logger := ctrl.Log.WithName("app")

	matrixConfig := cfg.MatrixConfig()
	higressConfig := cfg.GatewayConfig()
	if a.restCfg != nil && !cfg.UsesAIGateway() && cfg.HigressAdminUser != "" &&
		cfg.HigressAdminUser == cfg.MatrixAdminUser {
		kube, err := kubernetes.NewForConfig(a.restCfg)
		if err != nil {
			return fmt.Errorf("create admin credential store client: %w", err)
		}
		a.adminPasswords = &credentials.AdminPasswordStore{
			Secrets:  kube.CoreV1().Secrets(a.namespace),
			Name:     credentials.AdminPasswordSecretName(cfg.ControllerName),
			Initial:  cfg.MatrixAdminPassword,
			Username: cfg.MatrixAdminUser,
		}
		matrixConfig.AdminPasswordSource = func(ctx context.Context) (string, error) {
			return a.adminPasswords.Password(ctx, "matrix")
		}
		higressConfig.CanRecoverDefaultAdmin = a.createdAdmin.Load
		higressConfig.AdminPasswordSource = func(ctx context.Context) (string, error) {
			return a.adminPasswords.Password(ctx, "higress")
		}
	}
	a.matrixConfig = matrixConfig
	a.matrix = matrix.NewTuwunelClient(a.matrixConfig, nil)
	a.agentGen = agentconfig.NewGenerator(cfg.AgentConfig())
	a.shell = executor.NewShell(cfg.SkillsDir)
	a.packages = executor.NewPackageResolver("/tmp/import")

	// Credential provider sidecar — required for ai-gateway / external OSS /
	// worker STS issuance, optional otherwise.
	if cfg.CredentialProviderURL != "" {
		a.credProvider = credprovider.NewHTTPClient(cfg.CredentialProviderURL, nil)
		// Note: a.stsService is constructed in initServiceLayer, after the
		// controller-runtime Manager (and its client.Client) is built, since
		// the accessresolver needs to read Worker/Manager CRs.
		logger.Info("credential-provider sidecar configured", "url", cfg.CredentialProviderURL)
	}
	if a.credProvider != nil {
		a.packages.CredClient = a.credProvider
	}

	// Gateway client — provider-driven.
	if cfg.UsesAIGateway() {
		if a.credProvider == nil {
			return fmt.Errorf("ai-gateway provider requires AGENTTEAMS_CREDENTIAL_PROVIDER_URL to be set")
		}
		tm := credprovider.NewTokenManager(a.credProvider, credprovider.IssueRequest{
			SessionName: "agentteams-controller",
			Entries:     accessresolver.ControllerDefaults(cfg.OSSBucket, cfg.GWGatewayID),
		})
		cred := credprovider.NewAliyunCredential(tm)
		cli, err := gateway.NewAIGatewayClient(cfg.AIGatewayConfig(), cred)
		if err != nil {
			return fmt.Errorf("create ai-gateway client: %w", err)
		}
		a.gateway = cli
		logger.Info("gateway provider: ai-gateway (APIG)", "region", cfg.Region, "gatewayId", cfg.GWGatewayID)
	} else {
		if cfg.KubeMode == "embedded" {
			higressConfig.ModelTurnActive = a.modelTurnActive
		}
		a.gateway = gateway.NewHigressClient(higressConfig, nil)
		logger.Info("gateway provider: higress", "url", cfg.HigressBaseURL)
	}

	// Storage client — provider-driven. The OSS client reuses the MinIO
	// implementation (both speak the mc CLI); when talking to external
	// OSS the mc credentials are sourced per-invocation from the
	// credential-provider sidecar via a CredentialSource, and the admin
	// API is unavailable (buckets/users/policies are provisioned externally).
	mcClient := oss.NewMinIOClient(cfg.OSSConfig())
	if cfg.UsesExternalOSS() {
		if a.credProvider == nil {
			return fmt.Errorf("oss provider requires AGENTTEAMS_CREDENTIAL_PROVIDER_URL to be set")
		}
		if cfg.OSSConfig().Endpoint == "" {
			return fmt.Errorf("oss provider requires AGENTTEAMS_FS_ENDPOINT to be set (endpoint is no longer returned by the credential-provider sidecar)")
		}
		gatewayID := ""
		if cfg.UsesAIGateway() {
			gatewayID = cfg.GWGatewayID
		}
		tm := credprovider.NewTokenManager(a.credProvider, credprovider.IssueRequest{
			SessionName: "agentteams-controller",
			Entries:     accessresolver.ControllerDefaults(cfg.OSSBucket, gatewayID),
		})
		mcClient = mcClient.WithCredentialSource(&ossControllerCredSource{tm: tm})
		a.oss = mcClient
		logger.Info("storage provider: oss (external)", "bucket", cfg.OSSBucket)
	} else if cfg.UsesExternalS3() {
		// External S3-compatible backend (e.g. RustFS): fixed credentials
		// from env, and — unlike external OSS — the MinIO-compatible admin
		// API is available, so the controller keeps managing per-worker
		// users/policies via mc.
		if cfg.OSSConfig().Endpoint == "" {
			return fmt.Errorf("s3 provider requires AGENTTEAMS_FS_ENDPOINT to be set")
		}
		a.oss = mcClient
		if cfg.HasMinIOAdmin() {
			a.ossAdmin = oss.NewMinIOAdminClient(cfg.OSSConfig())
		}
		logger.Info("storage provider: s3 (external)", "bucket", cfg.OSSBucket)
	} else {
		a.oss = mcClient
		logger.Info("storage provider: minio (embedded)", "bucket", cfg.OSSBucket)
		if cfg.HasMinIOAdmin() {
			a.ossAdmin = oss.NewMinIOAdminClient(cfg.OSSConfig())
		}
	}
	return nil
}

// ossControllerCredSource is an oss.CredentialSource that pulls fresh
// controller-scoped STS triples from a credprovider.TokenManager.
type ossControllerCredSource struct {
	tm *credprovider.TokenManager
}

func (s *ossControllerCredSource) Resolve(ctx context.Context) (oss.Credentials, error) {
	t, err := s.tm.Token(ctx)
	if err != nil {
		return oss.Credentials{}, err
	}
	return oss.Credentials{
		AccessKeyID:     t.AccessKeyID,
		AccessKeySecret: t.AccessKeySecret,
		SecurityToken:   t.SecurityToken,
	}, nil
}

// Only embedded agents are addressable by container name. A missing signal
// must not keep a stale grant alive for a stopped or unsupported Harness.
func (a *App) modelTurnActive(ctx context.Context, consumer string) bool {
	var host string
	if consumer == "manager" {
		host = authpkg.ResourcePrefix(a.cfg.ResourcePrefix).ManagerDefaultName()
	} else if worker, ok := strings.CutPrefix(consumer, "worker-"); ok && worker != "" {
		host = a.cfg.ContainerPrefix + worker
	}
	if len(validation.IsDNS1123Label(host)) != 0 {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+":"+service.WorkerConsolePortDefault+"/healthz", nil)
	if err != nil {
		return false
	}
	client := http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var health struct {
		Runtime string `json:"runtime"`
		Active  bool   `json:"active"`
	}
	return resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&health) == nil &&
		health.Runtime == backend.RuntimeCodex && health.Active
}

func (a *App) initBackends(_ context.Context) error {
	if a.mgr == nil {
		// R3-2 P7: no controller-manager means no worker backends to
		// register (embedded kine off); container lifecycle is driven
		// by the service reconcile driver instead.
		ctrl.Log.WithName("app").Info("AGENTTEAMS_KINE=off: skipping worker backends")
		return nil
	}
	if a.cfg.KubeMode == "embedded" && a.ossAdmin != nil && a.cfg.PromptOriginPublicKey == "" {
		privateKey, publicKey, err := promptsigner.LoadOrCreateKey(a.cfg.DataDir)
		if err != nil {
			return fmt.Errorf("initialize embedded prompt origin signer: %w", err)
		}
		a.cfg.PromptOriginPrivateKey, a.cfg.PromptOriginPublicKey = privateKey, publicKey
	}
	// Initialize the remote-cluster k8s client cache when the credential
	// provider sidecar is configured. The cache holds references to
	// mgr.GetClient() and the credential client; actual List calls happen
	// later from the maintenance loop and from GetOrCreate, by which time
	// the manager's cache will be running.
	if a.credProvider != nil {
		a.remoteClientCache = remoteclient.NewCache(remoteclient.CacheConfig{
			CredClient:     a.credProvider,
			CtrlClient:     a.mgr.GetClient(),
			Scheme:         a.scheme,
			ControllerName: a.cfg.ControllerName,
		})
	}
	workerBackends := buildWorkerBackends(a.cfg, a.scheme, a.remoteClientCache, a.mgr.GetEventRecorderFor("agentteams-controller"))
	a.registry = backend.NewRegistry(workerBackends)
	return nil
}

func (a *App) initControllerManager(ctx context.Context) error {
	var err error
	if a.cfg.KubeMode == "embedded" {
		a.restCfg, err = a.startEmbedded(ctx)
	} else {
		a.restCfg, err = a.startInCluster()
	}
	return err
}

// initFieldIndexers registers the Team membership reverse lookup used by auth
// enrichment, REST validation, and Worker-triggered Team reconciliation.
func (a *App) initFieldIndexers(ctx context.Context) error {
	if a.mgr == nil {
		return nil
	}
	idx := a.mgr.GetFieldIndexer()
	if err := service.IndexWakeRoutes(ctx, idx); err != nil {
		return fmt.Errorf("index Matrix wake routes: %w", err)
	}
	if err := idx.IndexField(ctx, &v1beta1.Team{}, controller.TeamWorkerMembersField, func(obj crclient.Object) []string {
		team, ok := obj.(*v1beta1.Team)
		if !ok {
			return nil
		}
		names := make([]string, 0, len(team.Spec.WorkerMembers))
		for _, ref := range team.Spec.WorkerMembers {
			if ref.Name != "" {
				names = append(names, ref.Name)
			}
		}
		return names
	}); err != nil {
		return fmt.Errorf("index team workerMembers name: %w", err)
	}
	if err := idx.IndexField(ctx, &v1beta1.Team{}, controller.TeamExternalAgentMembersField, func(obj crclient.Object) []string {
		team, ok := obj.(*v1beta1.Team)
		if !ok {
			return nil
		}
		names := make([]string, 0, len(team.Spec.ExternalAgentMembers))
		for _, ref := range team.Spec.ExternalAgentMembers {
			if ref.Name != "" {
				names = append(names, ref.Name)
			}
		}
		return names
	}); err != nil {
		return fmt.Errorf("index team externalAgentMembers name: %w", err)
	}
	if err := idx.IndexField(ctx, &v1beta1.ExternalAgent{}, authpkg.ExternalAgentBindingTokenField, func(obj crclient.Object) []string {
		agent, ok := obj.(*v1beta1.ExternalAgent)
		if !ok || agent.Status.BindingTokenHash == "" {
			return nil
		}
		return []string{agent.Status.BindingTokenHash}
	}); err != nil {
		return fmt.Errorf("index external agent binding token hash: %w", err)
	}
	return nil
}

// buildExternalAgentStore resolves AGENTTEAMS_EXTERNAL_AGENT_BACKEND:
//
//	""/"cr"  -> CR-backed store (default, rollback path)
//	"service" -> service-backed store; requires ServiceURL + InternalToken and
//	             fails startup when either is missing (never silently CR)
//	"auto"    -> service when ServiceURL + InternalToken are both set, else CR
func buildExternalAgentStore(cfg *config.Config, c crclient.Client, namespace string) (authpkg.ExternalAgentStore, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.ExternalAgentBackend))
	if mode == "" {
		mode = "cr"
	}
	switch mode {
	case "cr":
		return authpkg.NewCRExternalAgentStore(c, namespace), nil
	case "service":
		if strings.TrimSpace(cfg.ServiceURL) == "" || strings.TrimSpace(cfg.InternalToken) == "" {
			return nil, fmt.Errorf("AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service requires AGENTTEAMS_SERVICE_URL and AGENTTEAMS_INTERNAL_TOKEN")
		}
		return authpkg.NewServiceExternalAgentStore(cfg.ServiceURL, cfg.InternalToken), nil
	case "auto":
		if strings.TrimSpace(cfg.ServiceURL) != "" && strings.TrimSpace(cfg.InternalToken) != "" {
			return authpkg.NewServiceExternalAgentStore(cfg.ServiceURL, cfg.InternalToken), nil
		}
		return authpkg.NewCRExternalAgentStore(c, namespace), nil
	default:
		return nil, fmt.Errorf("unsupported AGENTTEAMS_EXTERNAL_AGENT_BACKEND %q (want cr, service or auto)", cfg.ExternalAgentBackend)
	}
}

func (a *App) initAuth(ctx context.Context) error {
	logger := ctrl.Log.WithName("app")

	// R3 native ExternalAgent backend: one shared store for the bt-
	// authenticator, the EA handler, the grant helpers, the invite syncer and
	// the internal export. Validation happens even when auth is disabled so a
	// misconfigured service mode never boots.
	var eaClient crclient.Client
	if a.mgr != nil {
		eaClient = a.mgr.GetClient()
	}
	eaStore, eaErr := buildExternalAgentStore(a.cfg, eaClient, a.namespace)
	if eaErr != nil {
		return eaErr
	}
	a.externalAgentStore = eaStore
	logger.Info("external agent backend configured", "backend", a.cfg.ExternalAgentBackend)

	// Deny-audit sink shared by both middleware arms: controller-side
	// authorization denials land in the controller dual-layer audit trail.
	// A denied request never reaches the service; the service records its own
	// 403 rows at its registration-layer guard.
	//
	// This is an opt-in feature (AGENTTEAMS_AUDIT_DENY_ENABLED, default off).
	// When off, no hook is installed and 403 responses are byte-for-byte the
	// pre-existing behavior (no synchronous audit read/write on the deny path).
	var denyHook authpkg.DenyHook
	if a.cfg.AuditDenyEnabled {
		auditClient := audit.NewClient(a.oss)
		denyHook = func(ctx context.Context, caller *authpkg.CallerIdentity, req authpkg.AuthzRequest, err error) {
			auditClient.Record(ctx, audit.Event{
				Who: caller.Username, Role: caller.Role, OnBehalfOf: caller.OnBehalfOf, // Role is a string field
				Target: req.ResourceName, TargetTeam: req.ResourceTeam,
				Action: "authz_deny", Detail: err.Error(),
			})
		}
	}

	// R3-2 P3 (0.5b): AGENTTEAMS_AUTH_BACKEND selects the authentication
	// authority. "k8s" keeps TokenReview + Matrix + EA binding tokens;
	// "service" verifies at1. subject tokens via the service identity
	// face (no K8s, no CR reads). "auto" picks k8s when a REST config
	// exists, else the service backend. No available backend is a
	// startup failure: authentication is never silently disabled.
	backend := a.cfg.AuthBackend
	useK8s := backend == "k8s" || (backend == "auto" && a.restCfg != nil)
	useService := backend == "service" || (backend == "auto" && a.restCfg == nil)
	if useK8s && a.restCfg == nil {
		return fmt.Errorf("AGENTTEAMS_AUTH_BACKEND=k8s requires a REST config (embedded kine or incluster)")
	}
	if useService && (a.cfg.ServiceURL == "" || a.cfg.InternalToken == "") {
		return fmt.Errorf("AGENTTEAMS_AUTH_BACKEND=%s requires AGENTTEAMS_SERVICE_URL and AGENTTEAMS_INTERNAL_TOKEN", backend)
	}
	if useK8s {
		var err error
		a.k8sClient, err = kubernetes.NewForConfig(a.restCfg)
		if err != nil {
			return fmt.Errorf("create kubernetes client: %w", err)
		}
		authenticator := authpkg.NewTokenReviewAuthenticator(a.k8sClient, a.cfg.AuthAudience, authpkg.ResourcePrefix(a.cfg.ResourcePrefix))
		a.authCache = authenticator
		go authenticator.StartCleanup(ctx)
		// A2: L2 human identities authenticate with their Matrix access token
		// (whoami + Human CR accessibleTeams). The composite tries the SA path
		// first so existing SA-based callers are unaffected; a Matrix token
		// falls through to the Matrix authenticator.
		matrixAuth := authpkg.NewMatrixTokenAuthenticator(a.mgr.GetClient(), a.namespace, a.matrix)
		// #1681: the ExternalAgent binding token is a first-class platform
		// API bearer. It resolves before Matrix whoami so a bt- token never
		// triggers a homeserver round-trip.
		externalAgentAuth := authpkg.NewExternalAgentTokenAuthenticatorWithLookup(a.externalAgentStore)
		composite := authpkg.NewCompositeAuthenticator(authenticator, externalAgentAuth, matrixAuth)
		a.authCache = composite
		enricher := authpkg.NewCREnricher(a.mgr.GetClient(), a.namespace)
		authorizer := authpkg.NewAuthorizer()
		a.authMw = authpkg.NewMiddleware(composite, enricher, authorizer, a.mgr.GetClient(), a.namespace).WithDenyHook(denyHook)
		logger.Info("K8s SA + external-agent binding + Matrix token authentication enabled", "audience", a.cfg.AuthAudience)
	} else if useService {
		// Service backend: at1. subject tokens (verified by the service)
		// plus EA bt- binding tokens (store-backed). No CR enricher:
		// enrichment is deferred to the service read path (P5).
		serviceAuth := authpkg.NewServiceAuthenticator(a.cfg.ServiceURL, a.cfg.InternalToken)
		externalAgentAuth := authpkg.NewExternalAgentTokenAuthenticatorWithLookup(a.externalAgentStore)
		composite := authpkg.NewCompositeAuthenticator(serviceAuth, externalAgentAuth)
		a.authCache = composite
		a.authMw = authpkg.NewMiddleware(composite, nil, authpkg.NewAuthorizer(), nil, a.namespace).WithDenyHook(denyHook)
		logger.Info("service subject-token + external-agent binding authentication enabled", "backend", backend)
	} else {
		return fmt.Errorf("AGENTTEAMS_AUTH_BACKEND=%q has no available backend (need a REST config or AGENTTEAMS_SERVICE_URL)", backend)
	}
	return nil
}

func (a *App) initServiceLayer(_ context.Context) error {
	if a.mgr == nil {
		// R3-2 P7: the service layer (provisioner, deployer, skill
		// scanner) is CR-coupled; skip it when kine is off. HTTP
		// handlers that need it fail at request time instead of
		// blocking startup (same degraded posture as the no-kine
		// intent queue in internal_api).
		ctrl.Log.WithName("app").Info("AGENTTEAMS_KINE=off: skipping CR-coupled service layer")
		return nil
	}
	cfg := a.cfg

	// Build the STS service now that the controller-runtime Manager (and
	// thus client.Client) is available. The resolver reads Worker/Manager
	// CRs to translate CR-layer AccessEntries into the resolved form
	// expected by the credential-provider sidecar. In local higress+minio
	// deployments CredentialProviderURL is empty and the service stays nil.
	if a.credProvider != nil {
		gatewayID := ""
		if cfg.UsesAIGateway() {
			gatewayID = cfg.GWGatewayID
		}
		resolver := accessresolver.New(a.mgr.GetClient(), a.namespace, cfg.OSSBucket, gatewayID, authpkg.ResourcePrefix(cfg.ResourcePrefix))
		resolver.WithServiceReader(resourcereader.New(a.cfg.ServiceURL, a.cfg.InternalToken))
		a.stsService = credentials.NewSTSService(cfg.STSConfig(), resolver, a.credProvider)
	}

	var credStore service.CredentialStore
	if cfg.KubeMode == "incluster" && a.k8sClient != nil {
		credStore = &service.SecretCredentialStore{
			Client:         a.k8sClient,
			Namespace:      a.namespace,
			ControllerName: cfg.ControllerName,
			ResourcePrefix: authpkg.ResourcePrefix(cfg.ResourcePrefix),
		}
	} else {
		credStore = &service.FileCredentialStore{Dir: cfg.CredsDir()}
	}

	var workerReader crclient.Reader
	if a.ossAdmin != nil {
		workerReader = a.mgr.GetAPIReader()
	}
	a.provisioner = service.NewProvisioner(service.ProvisionerConfig{
		Matrix:            a.matrix,
		Gateway:           a.gateway,
		OSSAdmin:          a.ossAdmin,
		ProjectReader:     a.oss,
		WorkerReader:      workerReader,
		Creds:             credStore,
		K8sClient:         a.k8sClient,
		KubeMode:          cfg.KubeMode,
		Namespace:         a.namespace,
		AuthAudience:      cfg.AuthAudience,
		MatrixDomain:      cfg.MatrixDomain,
		AdminUser:         cfg.MatrixAdminUser,
		ResourcePrefix:    authpkg.ResourcePrefix(cfg.ResourcePrefix),
		ControllerName:    cfg.ControllerName,
		ManagerPassword:   cfg.ManagerPassword,
		ManagerGatewayKey: cfg.ManagerGatewayKey,
		ManagerEnabled:    cfg.ManagerEnabled,
		AIGatewayURL:      cfg.WorkerEnv.AIGatewayURL,
		ManagerModel:      cfg.ManagerModel,
		MatrixConfig:      a.matrixConfig,
		RemoteCache:       a.remoteClientCache,
	})

	a.envBuilder = service.NewWorkerEnvBuilder(cfg.WorkerEnv)

	if a.oss != nil {
		agentFSDir := ""
		if cfg.KubeMode == "embedded" {
			agentFSDir = cfg.AgentFSDir()
		}
		a.managerConfig = service.NewManagerConfigStore(service.ManagerConfigStoreConfig{
			OSS:          a.oss,
			MatrixDomain: cfg.MatrixDomain,
			AgentFSDir:   agentFSDir,
		})
	}

	skillscanCfg := skillscan.Config{
		KubeMode:       a.cfg.KubeMode,
		Client:         a.mgr.GetClient(),
		Namespace:      a.namespace,
		ResourcePrefix: authpkg.ResourcePrefix(a.cfg.ResourcePrefix),
		SocketPath:     a.cfg.SocketPath,
	}
	if a.cfg.ServiceURL != "" && a.cfg.InternalToken != "" {
		skillscanCfg.ResourceReader = resourcereader.New(a.cfg.ServiceURL, a.cfg.InternalToken)
	}
	a.skillScanner = skillscan.New(skillscanCfg)

	a.deployer = service.NewDeployer(service.DeployerConfig{
		AgentConfig:     a.agentGen,
		OSS:             a.oss,
		Executor:        a.shell,
		Packages:        a.packages,
		ManagerConfig:   a.managerConfig,
		AgentFSDir:      cfg.AgentFSDir(),
		WorkerAgentDir:  cfg.WorkerAgentDir(),
		MatrixDomain:    cfg.MatrixDomain,
		NacosCredClient: a.credProvider,
		SkillScanner:    a.skillScanner,
		RuntimeProjection: service.RuntimeProjectionConfig{
			AIGatewayURL: cfg.WorkerEnv.AIGatewayURL,
		},
	})

	return nil
}

func (a *App) initReconcilers(ctx context.Context) error {
	// R3-2 P4: the ServiceReconcileDriver replaces the CR watch event
	// source. With AGENTTEAMS_KINE=off it is the only reconcile driver,
	// so start it before the mgr guard; with kine on it can run alongside
	// the CR reconcilers (flag-gated, default off).
	if a.cfg.ReconcileDriverEnabled {
		if a.cfg.ServiceURL == "" || a.cfg.InternalToken == "" {
			return fmt.Errorf("AGENTTEAMS_RECONCILE_DRIVER_ENABLED requires AGENTTEAMS_SERVICE_URL and AGENTTEAMS_INTERNAL_TOKEN")
		}
		client := reconcile.NewClient(a.cfg.ServiceURL, a.cfg.InternalToken)
		driver := reconcile.NewDriver(client, reconcile.NewHTTPDispatcher(client), a.cfg.ReconcilePollInterval)
		a.wg.Go(func() {
			driver.Run(ctx, func(err error) {
				ctrl.Log.WithName("reconcile-driver").Error(err, "reconcile poll failed")
			})
		})
		if a.mgr == nil {
			ctrl.Log.WithName("app").Info("AGENTTEAMS_KINE=off: reconcile via ServiceReconcileDriver only")
			return nil
		}
	}
	if a.mgr == nil {
		return fmt.Errorf("controller manager unavailable: AGENTTEAMS_KINE=off requires AGENTTEAMS_RECONCILE_DRIVER_ENABLED=1 (R3-2 P4/P7)")
	}
	resourcePrefix := authpkg.ResourcePrefix(a.cfg.ResourcePrefix)
	var dynamicClient dynamic.Interface
	if a.restCfg != nil {
		var err error
		dynamicClient, err = dynamic.NewForConfig(a.restCfg)
		if err != nil {
			return fmt.Errorf("create dynamic client: %w", err)
		}
	}
	var remoteDynamicClientProvider backend.RemoteDynamicClientProvider
	if a.remoteClientCache != nil {
		remoteDynamicClientProvider = a.remoteClientCache
	}
	if _, err := (&controller.WorkerReconciler{
		AuthCache:                   a.authCache,
		HandoffMatrix:               a.provisioner.HandoffMatrix(),
		RuntimeStore:                &service.WorkerRuntimeStore{Storage: a.oss},
		MigrateWorkspacePrompts:     a.cfg.KubeMode == "embedded" && a.ossAdmin != nil && !a.cfg.UsesExternalS3(),
		Client:                      a.mgr.GetClient(),
		ObservabilityReader:         a.mgr.GetAPIReader(),
		Provisioner:                 a.provisioner,
		Deployer:                    a.deployer,
		Backend:                     a.registry,
		EnvBuilder:                  a.envBuilder,
		ResourcePrefix:              resourcePrefix,
		ManagerConfig:               a.managerConfig,
		DefaultRuntime:              a.cfg.DefaultWorkerRuntime,
		DefaultBackendRuntime:       a.cfg.WorkerBackendRuntime,
		ControllerName:              a.cfg.ControllerName,
		KubeMode:                    a.cfg.KubeMode,
		ContainerPrefix:             a.cfg.ContainerPrefix,
		GatewayClient:               a.gateway,
		DynamicClient:               dynamicClient,
		RemoteDynamicClientProvider: remoteDynamicClientProvider,
		AuthTokenExpirationSeconds:  a.cfg.AuthTokenExpirationSeconds,
		WorkerDepsStorageBucket:     a.cfg.WorkerDepsStorageBucket,
		WorkerDepsStorageEndpoint:   a.cfg.WorkerDepsStorageEndpoint,
		MountAuthType:               a.cfg.WorkerDepsMountAuthType,
		MountRoleName:               a.cfg.WorkerDepsMountRoleName,
	}).SetupWithManager(a.mgr); err != nil {
		return fmt.Errorf("setup WorkerReconciler: %w", err)
	}

	if _, err := (&controller.TeamReconciler{
		Client:              a.mgr.GetClient(),
		ObservabilityReader: a.mgr.GetAPIReader(),
		Provisioner:         a.provisioner,
		Deployer:            a.deployer,
		ManagerConfig:       a.managerConfig,
		DefaultRuntime:      a.cfg.DefaultWorkerRuntime,
		GatewayClient:       a.gateway,
		SystemAdminUser:     a.cfg.MatrixAdminUser,
	}).SetupWithManager(a.mgr); err != nil {
		return fmt.Errorf("setup TeamReconciler: %w", err)
	}

	if err := (&controller.HumanReconciler{
		SystemAdminUser: a.cfg.MatrixAdminUser,
		Client:          a.mgr.GetClient(),
		Provisioner:     a.provisioner,
		ManagerConfig:   a.managerConfig,
		Deployer:        a.deployer,
	}).SetupWithManager(a.mgr); err != nil {
		return fmt.Errorf("setup HumanReconciler: %w", err)
	}

	if a.cfg.ManagerEnabled {
		mgrReconciler := &controller.ManagerReconciler{
			ObservabilityReader: a.mgr.GetAPIReader(),
			Client:              a.mgr.GetClient(),
			Provisioner:         a.provisioner,
			Deployer:            a.deployer,
			Backend:             a.registry,
			EnvBuilder:          a.envBuilder,
			ResourcePrefix:      resourcePrefix,
			ManagerResources:    a.cfg.ManagerResources(),
			DefaultRuntime:      a.cfg.ManagerRuntime,
			ControllerName:      a.cfg.ControllerName,
			UserLanguage:        a.cfg.UserLanguage,
			UserTimezone:        a.cfg.UserTimezone,
			GatewayClient:       a.gateway,
		}
		if a.cfg.KubeMode == "embedded" {
			if a.ossAdmin != nil && !a.cfg.UsesExternalS3() {
				mgrReconciler.PromptMigrationStorage = a.oss
			}
			mgrReconciler.EmbeddedConfig = &controller.ManagerEmbeddedConfig{
				WorkspaceDir:       a.cfg.ManagerWorkspaceDir,
				HostShareDir:       a.cfg.HostShareDir,
				ExtraEnv:           a.cfg.ManagerAgentEnv(),
				ManagerConsolePort: a.cfg.ManagerConsolePort,
			}
		}
		if err := mgrReconciler.SetupWithManager(a.mgr); err != nil {
			return fmt.Errorf("setup ManagerReconciler: %w", err)
		}
	} else {
		ctrl.Log.WithName("app").Info("skipping ManagerReconciler because Manager provisioning is disabled")
	}

	if err := a.mgr.Add(&controller.AutoSleepController{
		Client:    a.mgr.GetClient(),
		Namespace: a.namespace,
	}); err != nil {
		return fmt.Errorf("setup worker auto-sleep: %w", err)
	}

	if err := a.mgr.Add(&agentteamsmetrics.CRCountCollector{
		Client:       a.mgr.GetClient(),
		Namespace:    a.namespace,
		SkipManagers: !a.cfg.ManagerEnabled,
	}); err != nil {
		return fmt.Errorf("setup CR count collector: %w", err)
	}

	return nil
}

func (a *App) adminPasswordRotation() *credentials.AdminPasswordRotation {
	if a.adminPasswords == nil {
		return nil
	}
	return &credentials.AdminPasswordRotation{
		Store:   a.adminPasswords,
		Matrix:  a.matrix.(*matrix.TuwunelClient),
		Higress: a.gateway.(*gateway.HigressClient),
	}
}

func (a *App) initHTTPServer(_ context.Context) error {
	// R3-2 P7: with AGENTTEAMS_KINE=off there is no controller-manager
	// client; the HTTP server starts with a nil CR client and the
	// service-backed paths (auth, status, reads, driver) carry the API.
	var mgrClient crclient.Client
	var apiReader crclient.Reader
	var handoffMatrix service.WorkerHandoffMatrix
	if a.mgr != nil {
		mgrClient = a.mgr.GetClient()
		apiReader = a.mgr.GetAPIReader()
	}
	if a.provisioner != nil {
		handoffMatrix = a.provisioner.HandoffMatrix()
	}
	var taskForgeGateway *taskforge.Gateway
	var taskForgeClient *taskforge.Client
	if a.cfg.TaskForgeURL != "" && a.cfg.TaskForgeClaimsSecret != "" {
		client, err := taskforge.NewClient(a.cfg.TaskForgeURL, a.cfg.TaskForgeClaimsSecret)
		if err != nil {
			return fmt.Errorf("taskforge client: %w", err)
		}
		client.Token = a.cfg.TaskForgeToken
		if a.cfg.TaskForgeTimeout > 0 && client.HTTP != nil {
			client.HTTP.Timeout = a.cfg.TaskForgeTimeout
		}
		taskForgeClient = client
		taskForgeGateway = taskforge.NewGateway(client)
		taskForgeGateway.Audience = a.cfg.TaskForgeClaimsAudience
	}
	var workflowRead server.WorkflowReadFunc
	if a.cfg.TaskForgeReadCutover && taskForgeClient != nil {
		audience := a.cfg.TaskForgeClaimsAudience
		serverWorkflowRead := func(ctx context.Context, projectUID string) (*server.DBWorkflowView, error) {
			cl := taskforge.Claims{ActorType: taskforge.ActorSystem, ActorID: "controller", Audience: audience, IssuedAt: time.Now().Unix()}
			wf, err := taskForgeClient.GetWorkflow(ctx, cl, projectUID)
			if err != nil {
				return nil, err
			}
			view := &server.DBWorkflowView{InstanceID: wf.InstanceID, Status: wf.Status, Version: wf.Version}
			for _, n := range wf.Nodes {
				view.Nodes = append(view.Nodes, server.DBWorkflowNode{NodeKey: n.NodeKey, Title: n.Title, Status: n.Status})
			}
			for _, e := range wf.Edges {
				view.Edges = append(view.Edges, server.DBWorkflowEdge{From: e.From, To: e.To})
			}
			return view, nil
		}
		workflowRead = serverWorkflowRead
	}
	// Meta cutover: /projects/{id}/meta + /tasks/{id}/meta from service
	// rows (fallback = legacy meta object; X-Workflow-Source reports the
	// source). Nil keeps the legacy behavior byte-for-byte.
	var taskForgeMetaReader server.TaskForgeReader
	if a.cfg.TaskForgeMetaCutover && taskForgeClient != nil {
		taskForgeMetaReader = &appTaskForgeMetaReader{client: taskForgeClient, audience: a.cfg.TaskForgeClaimsAudience}
	}
	// Knowledge-hierarchy project nodes are read whenever the task service is
	// configured; this is independent of the meta/route cutover flags and
	// does not change any existing project-read behavior.
	var projectNodesReader server.ProjectNodesReader
	if taskForgeClient != nil {
		projectNodesReader = &appTaskForgeMetaReader{client: taskForgeClient, audience: a.cfg.TaskForgeClaimsAudience}
	}
	// signal outbox mirror: controller-emitted signal events are also
	// published into the task module's transactional outbox when dual write
	// is on (the OSS signal file stays the legacy source of truth).
	var signalOutbox server.SignalOutboxFunc
	if a.cfg.TaskForgeDualWrite && taskForgeClient != nil {
		audience := a.cfg.TaskForgeClaimsAudience
		signalOutbox = func(ctx context.Context, eventKind, projectUID, taskID string, payload map[string]any) error {
			cl := taskforge.Claims{ActorType: taskforge.ActorSystem, ActorID: "controller-signal", Audience: audience, IssuedAt: time.Now().Unix()}
			return taskForgeClient.PublishEvent(ctx, cl, taskforge.PublishEventRequest{
				EventKind: eventKind, ProjectUID: projectUID, TaskID: taskID,
				Payload: payload, Source: "controller-signal",
			})
		}
	}
	// Dry-run reconciliation: read-only meta vs task-module
	// comparison served by GET /projects/{id}/meta:reconcile. The mirror
	// write was removed in a later cutover — the task module is the write authority.
	var taskReconcile server.TaskReconcileFunc
	if taskForgeClient != nil {
		audience := a.cfg.TaskForgeClaimsAudience
		claims := func() taskforge.Claims {
			return taskforge.Claims{ActorType: taskforge.ActorSystem, ActorID: "controller-reconcile", Audience: audience, IssuedAt: time.Now().Unix()}
		}
		taskReconcile = func(ctx context.Context, snap server.TaskSyncSnapshot) (server.TaskReconcileReport, error) {
			report, err := taskForgeClient.ReconcileProjectTasks(ctx, claims(), toProjectSnapshot(snap))
			if err != nil {
				return server.TaskReconcileReport{}, err
			}
			out := server.TaskReconcileReport{
				ProjectUID: report.ProjectUID, InSync: report.InSync,
				Expected: report.Expected, Mirrored: report.Mirrored,
				MissingTasks: report.MissingTasks, ExtraTasks: report.ExtraTasks,
			}
			for _, m := range report.ParentMismatches {
				out.ParentMismatches = append(out.ParentMismatches, server.TaskReconcileMismatch{
					TaskID: m.TaskID, MetaParent: m.MetaParent, ServiceParent: m.ServiceParent,
				})
			}
			return out, nil
		}
	}

	// task/v1 protocol state backend selection (task/v1 design): an invalid
	// AGENTTEAMS_TASKFORGE_TASK_V1_BACKEND value fails startup so a
	// misconfigured deployment never runs half-cutover.
	taskStateBackend, err := server.NewTaskStateBackend(a.cfg.TaskForgeTaskV1Backend, a.oss, &server.R1Dependencies{
		Client:   taskForgeClient,
		Audience: a.cfg.TaskForgeClaimsAudience,
	})
	if err != nil {
		return fmt.Errorf("task/v1 state backend: %w", err)
	}

	// R3-1: the indirect grant resolution (model-access preview, Human write
	// validation, worker/CLI model checks) reads the same service-owned
	// ModelAccessTable rows the public CRUD routes forward to. With the
	// cutover OFF (rollback) the lookup stays nil and the handlers keep the
	// legacy ModelAccessTable CRD read. With the cutover ON but no service
	// credentials it is an always-failing lookup: silently reading the CRD
	// projection instead would resolve grants against a store the cutover no
	// longer maintains.
	var modelAccessTables authpkg.ModelAccessTableLookup
	if a.cfg.ServiceModelAccessTableCutover {
		if strings.TrimSpace(a.cfg.ServiceURL) != "" && strings.TrimSpace(a.cfg.InternalToken) != "" {
			modelAccessTables = authpkg.NewServiceModelAccessTableLookup(a.cfg.ServiceURL, a.cfg.InternalToken)
		} else {
			modelAccessTables = authpkg.NewUnavailableModelAccessTableLookup(
				"model access table cutover is on but AGENTTEAMS_SERVICE_URL / AGENTTEAMS_INTERNAL_TOKEN are not configured; cannot read the service-owned grant tables")
		}
	}

	a.httpServer = server.NewHTTPServer(a.cfg.HTTPAddr, server.ServerDeps{
		DefaultBackendRuntime: a.cfg.WorkerBackendRuntime,
		HandoffMatrix:         handoffMatrix,
		Client:                mgrClient,
		APIReader:             apiReader,
		Backend:               a.registry,
		Gateway:               a.gateway,
		OSS:                   a.oss,
		STS:                   a.stsService,
		AuthMw:                a.authMw,
		AuthCache:             a.authCache,
		KubeMode:              a.cfg.KubeMode,
		Version:               a.cfg.Version,
		Namespace:             a.namespace,
		ControllerName:        a.cfg.ControllerName,
		SocketPath:            a.cfg.SocketPath,
		ContainerPrefix:       a.cfg.ContainerPrefix,
		ResourcePrefix:        a.cfg.ResourcePrefix,
		MatrixConfig:          a.matrixConfig,
		MatrixClient:          a.matrix,
		PromptOriginPublicKey: a.cfg.PromptOriginPublicKey,
		Provisioner:           a.provisioner,

		AdminPasswordRotation:          a.adminPasswordRotation(),
		InternalToken:                  a.cfg.InternalToken,
		KineEnabled:                    a.cfg.KineEnabled,
		ServiceURL:                     a.cfg.ServiceURL,
		ReMeServiceURL:                 a.cfg.ReMeServiceURL,
		ReMeAutoProvision:              a.cfg.ReMeAutoProvision,
		ServiceManagerCutover:          a.cfg.ServiceManagerCutover,
		ServiceWorkerReadCutover:       a.cfg.ServiceWorkerReadCutover,
		ServiceTeamReadCutover:         a.cfg.ServiceTeamReadCutover,
		ServiceHumanReadCutover:        a.cfg.ServiceHumanReadCutover,
		ServiceHumanWriteCutover:       a.cfg.ServiceHumanWriteCutover,
		ServiceTeamWriteCutover:        a.cfg.ServiceTeamWriteCutover,
		ServiceWorkerWriteCutover:      a.cfg.ServiceWorkerWriteCutover,
		ServiceModelAccessTableCutover: a.cfg.ServiceModelAccessTableCutover,
		ModelAccessTables:              modelAccessTables,
		ExternalAgentBackend:           a.externalAgentStore,
		TaskForgeURL:                   a.cfg.TaskForgeURL,
		TaskForgeToken:                 a.cfg.TaskForgeToken,
		TaskForgeEnabled:               a.cfg.TaskForgeEnabled,
		WorkerEnvBuilder:               a.envBuilder,
		GatewayURL:                     a.cfg.WorkerEnv.AIGatewayURL,
		DefaultWorkerRuntime:           a.cfg.DefaultWorkerRuntime,
		DefaultManagerRuntime:          a.cfg.ManagerRuntime,
		DefaultModel:                   a.cfg.DefaultModel,
		VoiceNavigationModel:           a.cfg.VoiceNavigationModel,
		DefaultTimezone:                a.cfg.UserTimezone,
		WorkerAgentDir:                 a.cfg.WorkerAgentDir(),
		PluginDir:                      a.cfg.PluginDir(),
		SkillScanner:                   a.skillScanner,
		TaskForgeGateway:               taskForgeGateway,
		TaskForgeClient:                taskForgeClient,
		ControllerURL:                  a.cfg.ControllerURL,
		TaskStateBackend:               taskStateBackend,
		TaskStateBackendIsR1:           server.TaskStateBackendNameIsR1(a.cfg.TaskForgeTaskV1Backend),
		TaskForgeTaskListCutover:       a.cfg.TaskForgeTaskListCutover,
		TaskForgeClaimsAudience:        a.cfg.TaskForgeClaimsAudience,
		TaskReconcile:                  taskReconcile,
		TaskForgeMetaReader:            taskForgeMetaReader,
		ProjectNodesReader:             projectNodesReader,
		SignalOutbox:                   signalOutbox,
		WorkflowRead:                   workflowRead,
		TaskForgeRoutesCutover:         a.cfg.TaskForgeRoutesCutover,
		TaskForgeRecoveryCutover:       a.cfg.TaskForgeRecoveryCutover,
		TaskForgeDualWriteRequired:     a.cfg.TaskForgeDualWriteRequired,
		TaskForgeStopMetaWrites:        a.cfg.TaskForgeStopMetaWrites,
		TaskDispatchRequireMatrixReady: a.cfg.TaskDispatchRequireMatrixReady,
	})

	// The manager runs this job only on the elected controller replica.
	// R3-2 P7: all remaining registrations are manager runnables
	// (CR-coupled background jobs); skip the whole block with no mgr.
	if a.mgr != nil {
		if err := a.mgr.Add(manager.RunnableFunc(a.httpServer.RunTaskRoomAutoArchive)); err != nil {
			return err
		}

		// ReMe wiring refresh for existing workers. CreateWorker / UpdateWorker
		// only converge workers touched through the API; a worker recreated by the
		// reconciler (raw CR patch, image rollout) or left running across a ReMe
		// service-URL cutover keeps the endpoint baked into its durable
		// profile-patch object. Converge every DSH worker onto the live
		// ReMeServiceURL once at controller start (leader replica only).
		if a.cfg.ReMeServiceURL != "" && a.cfg.InternalToken != "" && a.oss != nil {
			replayer := server.NewReMeReplayer(a.cfg.ReMeServiceURL, a.cfg.InternalToken, a.oss, a.cfg.ReMeAutoProvision, nil)
			refresher := server.NewReMeWiringRefresher(a.mgr.GetClient(), a.namespace, replayer, a.registry, a.cfg.KubeMode)
			if err := a.mgr.Add(refresher); err != nil {
				return fmt.Errorf("setup reme wiring refresher: %w", err)
			}
		}

		// Optional controller → service observation writeback. Opt-in via
		// AGENTTEAMS_SERVICE_URL; without it this changes nothing.
		if a.cfg.ServiceURL != "" && a.cfg.InternalToken != "" {
			pusher := server.NewStatusPusher(a.mgr.GetClient(), a.namespace, a.cfg.ServiceURL, a.cfg.InternalToken)
			if err := a.mgr.Add(pusher); err != nil {
				return fmt.Errorf("setup status pusher: %w", err)
			}
		} else if a.cfg.ServiceURL != "" || a.cfg.InternalToken != "" {
			// One-sided service configuration silently does nothing; say so at
			// startup so a half-typed env pair is found immediately.
			ctrl.Log.WithName("app").Info("service writeback disabled: AGENTTEAMS_SERVICE_URL and AGENTTEAMS_INTERNAL_TOKEN must both be set",
				"service_url_set", a.cfg.ServiceURL != "", "internal_token_set", a.cfg.InternalToken != "")
		}

		// Optional controller → service Human/Team projection. The isolated and
		// embedded stacks run with the TaskForge pair only, so fall back to it
		// when the dedicated ServiceURL/InternalToken pair is unset.
		projectionURL, projectionToken := resourceProjectionTarget(a.cfg)
		// R3-2 P6: the projector is a CR read source; never register it
		// while kine is off or AGENTTEAMS_RESOURCE_PROJECTOR_ENABLED=0.
		if a.cfg.ResourceProjectorEnabled && a.cfg.KineEnabled && projectionURL != "" && projectionToken != "" {
			projector := server.NewResourceProjector(a.mgr.GetClient(), a.namespace, projectionURL, projectionToken)
			if err := a.mgr.Add(projector); err != nil {
				return fmt.Errorf("setup resource projector: %w", err)
			}
		} else if projectionURL != "" || projectionToken != "" {
			ctrl.Log.WithName("app").Info("resource projection disabled: service URL and internal token must both be available",
				"url_set", projectionURL != "", "token_set", projectionToken != "")
		}

		// Optional controller → service → Matrix project-room invitation sync for
		// direct human project ACL members. It shares the resource projector's
		// service endpoint/token resolution and the controller's existing Matrix
		// client, and is skipped when either side is unavailable.
		if projectionURL != "" && projectionToken != "" && a.matrix != nil {
			inviteSync := server.NewProjectRoomInviteSyncerWithAgents(a.mgr.GetClient(), a.namespace, a.matrix, projectionURL, projectionToken)
			inviteSync.ExternalAgents = a.externalAgentStore
			if err := a.mgr.Add(inviteSync); err != nil {
				return fmt.Errorf("setup project room invite sync: %w", err)
			}
		}
	}
	return nil
}

// resourceProjectionTarget resolves the service endpoint and shared bearer
// the resource projector should use. InternalToken is the controller's
// inbound service->controller bearer; the service's internal API uses the
// TaskForge internal token. Prefer the TaskForge token, and only fall back
// to InternalToken when a dedicated ServiceURL deployment has no TaskForge
// credential configured.
func resourceProjectionTarget(cfg *config.Config) (baseURL, token string) {
	if cfg == nil {
		return "", ""
	}
	baseURL = strings.TrimSpace(cfg.ServiceURL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(cfg.TaskForgeURL)
	}
	token = cfg.TaskForgeToken
	if token == "" && strings.TrimSpace(cfg.ServiceURL) != "" {
		token = cfg.InternalToken
	}
	return baseURL, token
}

// =========================================================================
// Controller-manager bootstrapping (embedded vs incluster)
// =========================================================================

func (a *App) startEmbedded(ctx context.Context) (*rest.Config, error) {
	logger := ctrl.Log.WithName("app")
	cfg := a.cfg
	if !cfg.KineEnabled {
		// R3-2 P1: AGENTTEAMS_KINE=off skips kine/apiserver/mgr. The
		// downstream init steps guard on a.mgr == nil and fail fast
		// until P7 completes the no-kine startup.
		logger.Info("AGENTTEAMS_KINE=off: skipping kine, kube-apiserver and controller-manager")
		return nil, nil
	}
	logger.Info("starting embedded mode", "dataDir", cfg.DataDir, "configDir", cfg.ConfigDir)

	kineServer, err := store.StartKine(ctx, store.Config{
		DataDir:       cfg.DataDir,
		ListenAddress: "127.0.0.1:2379",
	})
	if err != nil {
		return nil, fmt.Errorf("start kine: %w", err)
	}
	logger.Info("kine started", "endpoints", kineServer.ETCDConfig.Endpoints)

	restCfg, err := apiserver.Start(ctx, apiserver.Config{
		DataDir:    cfg.DataDir,
		EtcdURL:    "http://127.0.0.1:2379",
		BindAddr:   "127.0.0.1",
		SecurePort: "6443",
		CRDDir:     cfg.CRDDir,
	})
	if err != nil {
		return nil, fmt.Errorf("start embedded kube-apiserver: %w", err)
	}
	logger.Info("embedded kube-apiserver ready")

	a.mgr, err = ctrl.NewManager(restCfg, ctrl.Options{
		Scheme: a.scheme,
		Metrics: metricsserver.Options{
			BindAddress: a.cfg.MetricsBindAddr,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create controller manager: %w", err)
	}

	fw := watcher.New(cfg.ConfigDir, a.mgr.GetClient())
	if err := fw.InitialSync(ctx); err != nil {
		logger.Error(err, "initial sync failed (non-fatal)")
	}
	a.wg.Go(func() {
		if err := fw.Watch(ctx); err != nil && ctx.Err() == nil {
			logger.Error(err, "file watcher stopped unexpectedly")
		}
	})
	logger.Info("file watcher started", "dir", cfg.ConfigDir)

	return restCfg, nil
}

func (a *App) startInCluster() (*rest.Config, error) {
	logger := ctrl.Log.WithName("app")
	logger.Info("starting in-cluster mode")

	// AGENTTEAMS_CONTROLLER_NAME is mandatory in incluster mode: it drives the
	// leader election lease name, the agentteams.io/controller CR label
	// selector, and the agent pod template ConfigMap name. Running with
	// an empty value would silently collapse these three scopes onto
	// global defaults, causing cross-instance interference in the same
	// namespace. The Helm chart always sets this; fail fast when a
	// hand-rolled Deployment forgets it.
	if a.cfg.ControllerName == "" {
		return nil, fmt.Errorf("AGENTTEAMS_CONTROLLER_NAME is required in incluster mode")
	}

	restCfg := ctrl.GetConfigOrDie()
	leaseID := a.cfg.ControllerName + "-leader"
	opts := ctrl.Options{
		Scheme: a.scheme,
		Metrics: metricsserver.Options{
			BindAddress: a.cfg.MetricsBindAddr,
		},
		LeaderElection:                true,
		LeaderElectionID:              leaseID,
		LeaderElectionReleaseOnCancel: true,
	}
	if a.cfg.K8sNamespace != "" {
		opts.Cache.DefaultNamespaces = map[string]cache.Config{
			a.cfg.K8sNamespace: {},
		}
		opts.LeaderElectionNamespace = a.cfg.K8sNamespace
	}

	// Scope the informer cache to objects owned by this controller instance.
	// Cross-instance Worker/Manager/Team/Human CRs and their Pods become
	// invisible to the reconcilers, preventing double-reconcile when two
	// AgentTeams releases share a namespace. Writers (initializer, HTTP API,
	// team reconciler, file watcher) stamp the same label on create, so
	// this is closed loop.
	//
	// Note: production Pod CRUD in K8sBackend still goes through the direct
	// kubernetes.Interface client (see internal/backend/kubernetes.go), not
	// the manager cache, so narrowing the cache only scopes the event
	// stream feeding the Pod .Watches source — it does not affect Get/
	// Create/Delete by exact name.
	sel := labels.SelectorFromSet(labels.Set{v1beta1.LabelController: a.cfg.ControllerName})
	opts.Cache.ByObject = map[crclient.Object]cache.ByObject{
		&v1beta1.Worker{}:  {Label: sel},
		&v1beta1.Manager{}: {Label: sel},
		&v1beta1.Team{}:    {Label: sel},
		&v1beta1.Human{}:   {Label: sel},
		&corev1.Pod{}:      {Label: sel},
	}

	logger.Info("leader election configured",
		"leaseID", leaseID,
		"namespace", opts.LeaderElectionNamespace,
		"controllerName", a.cfg.ControllerName,
		"cacheLabelSelector", sel.String())
	var err error
	a.mgr, err = ctrl.NewManager(restCfg, opts)
	if err != nil {
		return nil, fmt.Errorf("create controller manager: %w", err)
	}
	return restCfg, nil
}

// =========================================================================
// In-container `agt` CLI bootstrap (embedded mode only)
// =========================================================================

// adminCLITokenPath is the well-known location where the embedded controller
// drops a long-lived admin SA token at startup. The path is also baked into
// the controller image as a default value of the `AGENTTEAMS_AUTH_TOKEN_FILE`
// env var (see Dockerfile / Dockerfile.embedded), so the bundled `agt`
// CLI auto-discovers it without per-call flags. Lives under /var/run because:
// (a) it's per-process-instance state that should not survive container
// removal, and (b) /var/run is tmpfs on most container runtimes which gives
// us free token rotation on every container start.
const adminCLITokenPath = "/var/run/agentteams/cli-token"

// bootstrapAdminCLIToken ensures the admin ServiceAccount exists, mints a
// fresh long-lived token for it, and writes it to adminCLITokenPath so the
// in-container `agt` CLI can authenticate without the operator having to
// pass `-e AGENTTEAMS_AUTH_TOKEN=…` on every `docker exec`.
//
// Failures here are surfaced to the caller but treated as non-fatal — the
// controller is still fully functional, only the in-container CLI sugar is
// degraded (operator can still hit the HTTP API directly with their own
// SA token, or re-run after a controller restart).
// bootstrapAdminSubjectToken issues an at1. admin subject token from the
// service identity face and writes it to adminCLITokenPath (R3-2 P3).
// Used when AGENTTEAMS_AUTH_BACKEND=service (or auto without a REST
// config, i.e. KINE=off), where no K8s SA token can be minted.
func bootstrapAdminSubjectToken(ctx context.Context, a *App) error {
	if a.cfg.ServiceURL == "" || a.cfg.InternalToken == "" {
		return fmt.Errorf("service auth backend not configured (AGENTTEAMS_SERVICE_URL / AGENTTEAMS_INTERNAL_TOKEN)")
	}
	authenticator := authpkg.NewServiceAuthenticator(a.cfg.ServiceURL, a.cfg.InternalToken)
	token, _, err := authenticator.IssueSubjectToken(ctx, "admin", "admin", "admin", 24*60*60)
	if err != nil {
		return fmt.Errorf("issue admin subject token: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(adminCLITokenPath), 0700); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(adminCLITokenPath), err)
	}
	if err := os.WriteFile(adminCLITokenPath, []byte(token+"\n"), 0600); err != nil {
		return fmt.Errorf("write %s: %w", adminCLITokenPath, err)
	}
	ctrl.Log.WithName("app").Info("admin CLI subject token written", "path", adminCLITokenPath)
	return nil
}

func bootstrapAdminCLIToken(ctx context.Context, prov *service.Provisioner) error {
	if prov == nil {
		return nil
	}
	if err := prov.EnsureAdminServiceAccount(ctx); err != nil {
		return fmt.Errorf("ensure admin SA: %w", err)
	}
	token, err := prov.RequestAdminSAToken(ctx)
	if err != nil {
		return fmt.Errorf("mint admin SA token: %w", err)
	}
	if token == "" {
		// k8sClient was nil — embedded mode without an apiserver should
		// never happen in practice, but this keeps the function safe to
		// call from unit-test wiring.
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(adminCLITokenPath), 0700); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(adminCLITokenPath), err)
	}
	if err := os.WriteFile(adminCLITokenPath, []byte(token+"\n"), 0600); err != nil {
		return fmt.Errorf("write %s: %w", adminCLITokenPath, err)
	}
	ctrl.Log.WithName("app").Info("admin CLI token written", "path", adminCLITokenPath)
	return nil
}

// =========================================================================
// Backend construction
// =========================================================================

// buildWorkerBackends selects the worker backend(s) based on kube mode.
// The scheme is threaded into the k8s backend so it can stamp CR-to-Pod
// controller OwnerReferences (see backend.CreateRequest.Owner); docker
// backend doesn't need it.
// Gateway selection is handled in initInfraClients via gateway.Client,
// so this function only cares about worker runtimes (docker vs k8s).
func buildWorkerBackends(cfg *config.Config, scheme *runtime.Scheme, remoteCache backend.RemoteClusterClientProvider, recorder record.EventRecorder) []backend.WorkerBackend {
	var workers []backend.WorkerBackend

	if cfg.KubeMode == "embedded" {
		dockerConfig := cfg.DockerConfig()
		dockerConfig.EventRecorder = recorder
		workers = append(workers, backend.NewDockerBackend(dockerConfig, cfg.ContainerPrefix))
	}

	effectiveBackend := cfg.WorkerBackend
	if effectiveBackend == "" && cfg.KubeMode == "incluster" {
		effectiveBackend = "k8s"
	}

	switch effectiveBackend {
	case "k8s":
		// remoteCache is nil when the credential provider sidecar is not
		// configured; in that case NewK8sBackendWithCache behaves
		// identically to NewK8sBackend.
		if k8s, err := backend.NewK8sBackendWithCache(cfg.K8sConfig(), cfg.ContainerPrefix, scheme, remoteCache); err != nil {
			log.Printf("[WARN] Failed to create K8s backend: %v", err)
		} else {
			workers = append(workers, k8s)
		}
	case "sandbox":
		log.Printf("[WARN] Worker backend %q is not supported in the open-source controller", effectiveBackend)
	}

	return workers
}

// toProjectSnapshot converts the server mirror image into the client payload
// used by both the dual write and the reconciliation.
// appTaskForgeMetaReader adapts the taskforge client to the server package's
// Meta-cutover reader. Claims come from the request context (the
// handler injects them from the authenticated caller); a missing context
// falls back to system claims (read-only surface).
type appTaskForgeMetaReader struct {
	client   *taskforge.Client
	audience string
}

func (a *appTaskForgeMetaReader) claims(ctx context.Context) taskforge.Claims {
	if cl, ok := taskforge.ClaimsFromContext(ctx); ok {
		return cl
	}
	return taskforge.Claims{ActorType: taskforge.ActorSystem, ActorID: "controller", Audience: a.audience, IssuedAt: time.Now().Unix()}
}

func (a *appTaskForgeMetaReader) GetProjectMeta(ctx context.Context, uid string) ([]byte, error) {
	return a.client.GetProjectMeta(ctx, a.claims(ctx), uid)
}

func (a *appTaskForgeMetaReader) GetTaskMeta(ctx context.Context, id string) ([]byte, error) {
	return a.client.GetTaskMeta(ctx, a.claims(ctx), id)
}

func (a *appTaskForgeMetaReader) GetProjectRooms(ctx context.Context, uid string) ([]byte, error) {
	return a.client.GetProjectRooms(ctx, a.claims(ctx), uid)
}

func (a *appTaskForgeMetaReader) PutProjectRoom(ctx context.Context, uid string, body []byte) (int, []byte, error) {
	return a.client.PutProjectRoom(ctx, a.claims(ctx), uid, body)
}

func (a *appTaskForgeMetaReader) DeleteProjectRoom(ctx context.Context, uid, roomID string) (int, []byte, error) {
	return a.client.DeleteProjectRoom(ctx, a.claims(ctx), uid, roomID)
}

func (a *appTaskForgeMetaReader) GetProjectEvents(ctx context.Context, uid string, limit int, cursor string) ([]byte, error) {
	return a.client.GetProjectEvents(ctx, a.claims(ctx), uid, limit, cursor)
}

func (a *appTaskForgeMetaReader) GetProjectHistory(ctx context.Context, uid string) ([]byte, error) {
	return a.client.GetProjectHistory(ctx, a.claims(ctx), uid)
}

func (a *appTaskForgeMetaReader) ListProjectNodes(ctx context.Context, uid string) ([]byte, error) {
	return a.client.ListProjectNodes(ctx, a.claims(ctx), uid)
}

func toProjectSnapshot(snap server.TaskSyncSnapshot) taskforge.ProjectSnapshot {
	mirror := taskforge.ProjectSnapshot{
		ProjectUID: snap.ProjectUID, ProjectKey: snap.ProjectKey, Title: snap.Title,
		TeamID: snap.TeamID, Status: snap.Status, Tasks: make([]taskforge.TaskSnapshot, 0, len(snap.Tasks)),
	}
	for _, t := range snap.Tasks {
		mirror.Tasks = append(mirror.Tasks, taskforge.TaskSnapshot{
			TaskID: t.TaskID, ParentTaskID: t.ParentTaskID, Title: t.Title,
			AssigneeID: t.AssigneeID, DependsOn: append([]string(nil), t.DependsOn...), Status: t.Status,
		})
	}
	return mirror
}
