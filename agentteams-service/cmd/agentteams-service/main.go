// Command agentteams-service is the service entrypoint.
//
// Boot order: config → log → db → migrate → module registry
// (kernel noop proves the lifecycle chain) → business wiring (resources
// store/handlers + identity review cache) → httpapi + uds health faces →
// wait for signal → graceful shutdown (HTTP faces first, then modules in
// reverse, then the DB pools deferred).
//
// Exit codes: 2 for configuration errors, 1 for runtime errors, 0 for a
// clean shutdown (and for disabled mode, which boots nothing).
package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/adapter"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/audit"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/config"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/db"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/gate"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/httpapi"
	idemstore "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/idem"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/identity"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/lease"
	klog "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/log"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/mfgraph"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/notify"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/operations"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/opsqual"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/outbox"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/policy"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/supervisor"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/uds"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/anchors"
	cfgmod "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/config"
	identitymod "github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/identity"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/knowledge"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/gateway"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory/meta"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/modelcatalog"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/reme"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/resources"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/selfupdate"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
	"github.com/agentscope-ai/AgentTeams/agentteams-service/modules/powercontext"
)

// waitForPCHealthy polls the restarted PowerContext adapter until /health/ready
// answers or the deadline expires; the adapter needs a few seconds to spawn
// the PC server and bind the UDS after Start.
func waitForPCHealthy(ctx context.Context, mod *powercontext.Module, timeout time.Duration) string {
	deadline := time.Now().Add(timeout)
	last := module.Health{Status: module.StatusDown, Detail: "not started"}
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err.Error()
		}
		last = mod.Health(ctx)
		if last.Status == module.StatusOK {
			return ""
		}
		time.Sleep(500 * time.Millisecond)
	}
	return string(last.Status) + ": " + last.Detail
}

// taskforgeModuleSpec builds the supervisor contract for the supervised task
// module (U5-2): the configured binary (default "taskforge", resolved on
// PATH; the service image places it at /usr/local/bin/taskforge), the UDS
// socket under ModuleSocketDir, and exactly the env the module binary reads
// — per-boot token, socket, DSNs, log level, protocol switch. The supervisor
// prepends os.Environ(), so nothing else is passed.
func taskforgeModuleSpec(bin, socketDir, token, logLevel, workDSN, opsDSN, cfgDSN, resDSN string, protocolEnforce bool) supervisor.Spec {
	socket := filepath.Join(socketDir, "taskforge.sock")
	return supervisor.Spec{
		ID: "taskforge", SocketPath: socket, Command: []string{bin},
		Env: []string{
			"MODULE_ID=taskforge", "MODULE_SOCKET=" + socket, "MODULE_INTERNAL_TOKEN=" + token,
			"TASKFORGE_WORK_DSN=" + workDSN, "TASKFORGE_OPS_DSN=" + opsDSN,
			"TASKFORGE_CFG_DSN=" + cfgDSN, "TASKFORGE_RES_DSN=" + resDSN,
			"TASKFORGE_LOG_LEVEL=" + logLevel, "TASKFORGE_PROTOCOL_ENFORCE=" + strconv.FormatBool(protocolEnforce),
		},
		ReadyTimeout: time.Minute, MaxRestarts: 3,
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func main() {
	os.Exit(run(os.Args[1:]))
}

// run is the testable entrypoint.
func run(args []string) int {
	cfg, err := config.Load(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 2
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	lg, err := klog.New(cfg.LogLevel, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "log:", err)
		return 2
	}

	if !cfg.Enabled {
		lg.Info("service disabled (G1 dual mode); nothing to do",
			"hint", "set "+config.EnvEnabled+"=true to serve the worker API")
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// ops-schema SQL (audit, idempotency, outbox) is schema-qualified with
	// the schema named by the OPS DSN, the same schema migrations create
	// the ops tables in. Parse it once at boot so a DSN without a database
	// segment fails fast instead of misdirecting writes at runtime.
	if cfg.OpsDSN != "" {
		opsSchema, err := db.SchemaOf(cfg.OpsDSN)
		if err != nil {
			lg.Error("parse ops schema", "err", err)
			return 1
		}
		opsqual.Set(opsSchema)
		lg.Info("ops schema", "schema", opsSchema)
	}

	sessDSN := ""
	if cfg.SessEnabled {
		sessDSN = cfg.SessDSN
	}
	pools, err := db.OpenAllWithSess(ctx, cfg.ResDSN, cfg.OpsDSN, cfg.WorkDSN, cfg.CfgDSN, sessDSN)
	if err != nil {
		lg.Error("open database pools", "err", err)
		return 1
	}
	defer pools.Close()
	// shutdownHooks release process-scoped resources (e.g. the scheduler /
	// scanner / notify runtime leases) so a replacement instance can fail over
	// without waiting for the lease TTL.
	var shutdownHooks []func(context.Context)
	// pcModule is the registered PowerContext module (A5); the module-update
	// health probe reconfigures and restarts it onto the activated bundle.
	var pcModule *powercontext.Module
	// A3 health-to-process probe for supervised module activations (set when
	// the taskforge supervisor starts).
	var processProbe module.ProcessProbe
	// modulesSup owns every supervised module process (taskforge and/or
	// mfgraph). Created lazily; shut down once at the end of run.
	var modulesSup *supervisor.Supervisor
	supervisorOrCreate := func() *supervisor.Supervisor {
		if modulesSup == nil {
			modulesSup = supervisor.New(lg.With("component", "supervisor"))
		}
		return modulesSup
	}
	var modulesStatusMounted bool
	// MFGraph module wiring (-): nil unless AGENTTEAMS_SERVICE_MFGRAPH_ENABLED.
	var mfgraphRuntime *mfgraph.Runtime
	var mfgraphMonitor *mfgraph.Monitor
	// defer closes over the variable, so it shuts down whichever supervisor
	// was created even when a later boot step fails.
	defer func() {
		if modulesSup != nil {
			modulesSup.Shutdown()
		}
	}()

	if err := db.MigrateAllWithSess(ctx, cfg.ResDSN, cfg.OpsDSN, cfg.WorkDSN, cfg.CfgDSN, sessDSN, cfg.ServiceID, lg); err != nil {
		lg.Error("run migrations", "err", err)
		return 1
	}
	if cfg.SessEnabled {
		lg.Info("session plane enabled", "schema", "sess")
	}
	// The platform model-template library is embedded in the binary and is
	// idempotently installed after migrations; catalog reads never depend on
	// a harness runtime or a live models.dev fetch.
	if err := modelcatalog.Seed(ctx, pools.Ops, cfg.ServiceID, lg.With("component", "model-catalog")); err != nil {
		lg.Error("seed model catalog", "err", err)
		return 1
	}

	// --- business wiring (R1 resources slice) -------------------------
	//
	// The store's transactions run on the res pool and address the ops
	// tables with schema-qualified names, so the ResDSN account must hold
	// INSERT/SELECT on ops (deployment prerequisite).
	store := resources.NewSQLStore(pools.Res)
	reviewClient := adapter.New(cfg.ControllerURL, cfg.InternalToken)
	reviews := identity.NewCache(reviewClient)

	idemStore := idemstore.NewSQLStore(pools.Res)
	handler := &resources.Handler{
		Store:                 store,
		Teams:                 store,
		Memberships:           store,
		Humans:                store,
		Managers:              store,
		ManagerDelete:         store,
		ManagerWrite:          store,
		HumanWrite:            store,
		TeamWrite:             store,
		WorkerPatch:           store,
		WorkerPromptSource:    reviewClient,
		ModelAccessTables:     store,
		ModelAccessTableWrite: store,
		CreationQuota:         store,
		Idem:                  idemStore,
		Log:                   lg.With("component", "resources"),
		DefaultRuntime:        cfg.DefaultWorkerRuntime,
		DefaultModel:          cfg.DefaultModel,
		Auditor:               &denyAuditor{db: pools.Res, log: lg.With("component", "audit")},
	}

	proxy := &resources.Proxy{
		Store:         store,
		ControllerURL: cfg.ControllerURL,
		Log:           lg.With("component", "proxy"),
	}
	status := &resources.StatusHandler{Store: store, Log: lg.With("component", "status")}
	resourceImport := &resources.ProjectionImportHandler{Store: store, Log: lg.With("component", "resource-import")}
	dispatcher := &outbox.Dispatcher{
		DB:       pools.Ops,
		Client:   reviewClient,
		Interval: cfg.OutboxInterval,
		Log:      lg.With("component", "outbox"),
	}

	// get-by-name cache-aside: the controller is authoritative
	// for execution state and existence; an unreachable controller degrades
	// to the stored row.
	handler.ResolveExecution = func(ctx context.Context, name string) (resources.Observed, int64, bool, error) {
		ex, err := reviewClient.Execution(ctx, name)
		if err != nil {
			if errors.Is(err, adapter.ErrNotFound) {
				return resources.Observed{}, 0, false, nil
			}
			return resources.Observed{}, 0, false, err
		}
		return resources.Observed{
			Phase:            ex.Phase,
			ContainerState:   ex.ContainerState,
			MatrixUserID:     ex.MatrixUserID,
			RoomID:           ex.RoomID,
			Message:          ex.Message,
			LastActiveAt:     parseObservedTime(ex.LastActiveAt),
			AgentStatus:      ex.AgentStatus,
			RunningTaskCount: ex.RunningTaskCount,
			LastRunAt:        parseObservedTime(ex.LastRunAt),
			LastFinishAt:     parseObservedTime(ex.LastFinishAt),
		}, ex.Generation, true, nil
	}

	reg := module.NewRegistry()
	if err := reg.Register(&noopModule{id: "kernel-noop"}); err != nil {
		lg.Error("register noop module", "err", err)
		return 1
	}
	if cfg.PowerContextEnabled {
		// PC server shutdown (uvicorn lifespan + SQLite) can exceed the kernel's
		// default shutdown window; give the module a bounded longer stop wait.
		pcStopWait := cfg.ShutdownTimeout
		if pcStopWait < 45*time.Second {
			pcStopWait = 45 * time.Second
		}
		pc := &powercontext.Module{
			Dir: cfg.PowerContextDir, Python: cfg.PowerContextPython,
			Socket: cfg.PowerContextSocket, StopWait: pcStopWait,
			Logger: lg.With("component", "powercontext"),
		}
		if err := reg.Register(pc); err != nil {
			lg.Error("register PowerContext module", "err", err)
			return 1
		}
		pcModule = pc
	}
	if err := reg.InitAll(ctx); err != nil {
		lg.Error("init modules", "err", err)
		return 1
	}
	if err := reg.StartAll(ctx); err != nil {
		lg.Error("start modules", "err", err)
		return 1
	}

	// --- kernel module manager + MFGraph wiring (MFGraph M1.0a -) ---
	//
	// The manager is built when the controller-facing module endpoints are
	// exposed or when MFGraph is wired: both need the install root and the
	// manifest reader, and MFGraph's activation restart goes through the same
	// health-to-process gate as any other binary module. With both flags off
	// this whole section (and every branch below keyed on cfg.MFGraph*) is
	// skipped, so the default boot path is unchanged.
	var mgr *module.Manager
	if cfg.ModulesEnabled || cfg.MFGraphEnabled {
		mgr = &module.Manager{Root: cfg.ModulesDir, AllowedChannels: cfg.ModulesChannels}
		if pools.Ops != nil && cfg.ModulesEnabled {
			mgr.Recorder = &module.SQLRecorder{DB: pools.Ops}
		}
		if cfg.ModulesEnabled && cfg.ModulesTrustedKey != "" {
			key, err := module.LoadPublicKey(cfg.ModulesTrustedKey)
			if err != nil {
				lg.Error("load module trusted key", "err", err)
				return 1
			}
			mgr.TrustedKey = key
		}
	}
	if cfg.MFGraphEnabled {
		mfToken := cfg.MFGraphInternalToken
		if mfToken == "" {
			mfToken = bootToken()
		}
		mfCfg := mfgraph.Config{
			DSN: cfg.MFGraphDSN, OpsDSN: effectiveMFGraphOpsDSN(cfg),
			DataDir: cfg.MFGraphDataDir, TenantID: cfg.MFGraphTenantID,
			Socket: cfg.MFGraphSocket, InternalToken: mfToken,
		}
		if err := mfCfg.Validate(); err != nil {
			lg.Error("mfgraph configuration", "err", err)
			return 2
		}
		// the migration command and the serve process share one env
		// source; the DSN is injected, never logged.
		mgr.Env = mfgraph.MigrationEnvFunc(mfCfg)
		mfgraphRuntime = mfgraph.NewRuntime(mgr, mfCfg, supervisorOrCreate(), lg.With("component", "mfgraph"))
		// start on the already-activated bundle when one is installed; a
		// missing bundle is not fatal (the activation probe starts it later).
		if err := mfgraphRuntime.Start(ctx); err != nil {
			lg.Error("start mfgraph module", "err", err)
			return 1
		}
		// the module's /readyz body is the host's only view of
		// checks.outbox (HTTP 200 even when the forwarder is stalled).
		mfgraphMonitor = &mfgraph.Monitor{
			Socket: mfCfg.Socket, Interval: cfg.MFGraphReadyInterval,
			Log: lg.With("component", "mfgraph-monitor"),
		}
		go mfgraphMonitor.Run(ctx)
	}

	api := httpapi.New(lg.With("component", "http"))
	// Module proxy limits are configured once (AGENTTEAMS_MODULE_PROXY_*) and
	// shared by every mounted module proxy; moduleProxyMounts is appended to
	// where the proxies are mounted below (still before ListenAndServe). A
	// route that opted into an explicit body cap is handed to the proxy's own
	// gate instead of the process-wide 1 MiB HTTP guard; routes without an
	// override keep the unchanged default guard.
	moduleLimits := moduleProxyLimits()
	if cfg.MFGraphEnabled {
		applyMFGraphProxyDefaults(&moduleLimits)
	}
	var moduleProxyMounts []string
	api.SetBodyLimitExempt(func(r *http.Request) bool {
		return resourceImportBodyExempt(r.URL.Path) ||
			moduleProxyBodyExempt(moduleLimits, moduleProxyMounts, r.URL.Path)
	})
	// Module-update freeze: module routes answer 503 while an activation runs.
	writeGate := gate.New()
	api.AddReadyCheck("db", func(ctx context.Context) module.Health {
		if err := pools.Health(ctx); err != nil {
			// Detail must stay DSN-free: /readyz is unauthenticated and a
			// raw driver error can carry host/port/user. The full
			// error stays in the server log for diagnosis.
			lg.Warn("readyz db check failed", "err", err)
			return module.Health{Status: module.StatusDown, Detail: "database unreachable"}
		}
		return module.Health{Status: module.StatusOK}
	})
	api.AddReadyCheck("modules", reg.HealthAll)

	// PowerContext anchor registry + internal UDS proxy (A5). The proxy is
	// only mounted when the anchor registry is available: without it the
	// scope/actor guards would have nothing to check against.
	internalAuth := func(h http.Handler) http.Handler {
		return httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, h)
	}
	// internalClaimsIdentity projects the verified internal claims
	// (task.Caller) onto the kernel identity context the public-service
	// handlers read (knowledge, model catalog). Only controller-gateway
	// callers reach these internal mounts; the mapping keeps the handlers'
	// own policy checks intact.
	internalClaimsIdentity := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := task.CallerFromRequest(r)
			id := &identity.Identity{Role: identity.RoleHuman, Username: c.ActorID, Team: c.TeamUID}
			switch c.ActorType {
			case "system":
				id.Role = identity.RoleAdmin
			case "manager":
				id.Role = identity.RoleManager
			case "team_leader", "leader":
				id.Role = identity.RoleTeamLeader
			case "worker":
				id.Role = identity.RoleWorker
			case "external":
				// External assistants follow the owner's anchors read-only;
				// external workers carry no owner and stay outside owner scopes.
				id.Role = identity.RoleExternalAgent
				id.OwnerHuman = c.OwnerHumanID
			}
			if id.Username == "" {
				id.Username = "internal"
			}
			if len(c.Teams) > 0 {
				id.Teams = append([]string(nil), c.Teams...)
			} else if id.Team != "" {
				id.Teams = []string{id.Team}
			}
			r = r.WithContext(identity.WithIdentity(r.Context(), id))
			h.ServeHTTP(w, r)
		})
	}
	// Derived KB freshness (design 1412-02 §5.5): memory gateway writes mark
	// the anchor's knowledge scope dirty via this callback so the projection
	// reports stale immediately; the knowledge source is created later in
	// this function and installs the real implementation.
	var markKnowledgeScopeDirty func(scopeID string)
	var anchorStore *anchors.Store
	if pools.Ops != nil {
		anchorStore = &anchors.Store{DB: pools.Ops}
		anchorHandler := &anchors.Handler{Store: anchorStore}
		api.Mount("POST /internal/v1/mem/anchors", internalAuth(http.HandlerFunc(anchorHandler.UpsertHTTP)))
		api.Mount("GET /internal/v1/mem/anchors-by-scope/{pc_scope_id}", internalAuth(http.HandlerFunc(anchorHandler.ByScopeHTTP)))
		api.Mount("GET /internal/v1/mem/anchors/{anchor_type}/{anchor_id}", internalAuth(http.HandlerFunc(anchorHandler.GetHTTP)))
		// Memory gateway: internal face only, with actor claims authorization.
		// The content backend is the PowerContext module proxy when that proxy
		// is mounted; otherwise operations answer an honest 503 from the
		// unwired backend. Disabled by default; config validation requires the
		// ops DSN and a non-empty claims secret when it is enabled.
		if cfg.MemoryGatewayEnabled {
			if cfg.ClaimsSecret == "" {
				lg.Warn("refusing to mount memory gateway", "reason", "claims secret is empty")
			} else {
				backend := gateway.Backend(gateway.NewUnwiredBackend("powercontext proxy is disabled"))
				// One meta store backs both the outbox (same-transaction
				// events) and the memory_idempotency records that make
				// PCProxyBackend.Create honor the Store contract's
				// Idempotency-Key semantics.
				metaStore := meta.NewMySQL(pools.Ops)
				// Async export job face (design 1412-02 §4.1 L196 + §4.4
				// L227/L231). v1 object store for the blobs: the service's
				// only S3 credential set (AGENTTEAMS_SERVICE_KNOWLEDGE_S3_*)
				// — one shared bucket, blobs under the memory-exports/
				// prefix (design §2: ObjectStore S3 = blobs/exports/
				// backups). Without usable credentials the face stays
				// honestly disabled (POST export -> 503), never a job queue
				// that can never drain.
				var (
					exportJobs  gateway.ExportJobStore
					exportUp    gateway.ObjectUploader
					exportStore *knowledge.S3Store
				)
				if ep := os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ENDPOINT"); ep != "" && os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ACCESS_KEY") != "" {
					exportBucket := os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_BUCKET")
					if exportBucket == "" {
						exportBucket = "agentteams-storage"
					}
					if st, err := knowledge.NewS3Store(knowledge.S3Config{
						Endpoint:  ep,
						AccessKey: os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ACCESS_KEY"),
						SecretKey: os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_SECRET_KEY"),
						Bucket:    exportBucket,
						Region:    os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_REGION"),
					}); err != nil {
						lg.Warn("memory export object store not usable; export face stays disabled", "err", err.Error())
					} else {
						exportStore = st
						exportJobs = gateway.NewExportJobStore(metaStore)
						exportUp = memoryExportUploader{store: st}
					}
				} else {
					lg.Warn("memory export face disabled", "hint", "set AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ENDPOINT/_ACCESS_KEY (shared with the knowledge object store)")
				}
				if cfg.PowerContextProxyEnabled {
					if base, err := gateway.LoopbackBaseURL(cfg.ListenAddr, gateway.Prefix); err != nil {
						lg.Warn("memory gateway content backend stays unwired", "reason", err.Error())
					} else {
						backend = gateway.NewPCProxyBackend(gateway.PCProxyConfig{
							BaseURL: base, Token: cfg.InternalToken, Scopes: anchorStore, Idem: metaStore,
							// The deployed module directory carries
							// manifest.json (module version/source facts
							// for the ops face, design §4.3).
							ModuleDir: cfg.PowerContextDir,
						})
					}
				}
				gw, err := gateway.New(gateway.Config{
					Backend: backend, Registry: anchorStore, Meta: gateway.NewOutboxStore(metaStore),
					BearerToken: cfg.InternalToken, ClaimsAudience: cfg.ClaimsAudience,
					ClaimsSecret: cfg.ClaimsSecret, ClaimsSecretPrevious: cfg.ClaimsSecretPrevious,
					ExportJobs: exportJobs, Uploader: exportUp,
					OnWrite: func(a memory.Anchor) {
						if markKnowledgeScopeDirty != nil {
							markKnowledgeScopeDirty(a.String())
						}
					},
				})
				if err != nil {
					lg.Warn("refusing to mount memory gateway", "reason", err.Error())
				} else {
					gw.Mount(api)
					lg.Info("memory gateway mounted", "prefix", gateway.Prefix)
					// W4 outbox worker (design 1412-02 L157): delivers pending
					// rows in seq order (v1 = validate + stamp published_at;
					// failure -> attempts++/last_error). Never blocks writes;
					// exits with the service shutdown context.
					publisher := gateway.NewOutboxPublisher(gateway.NewOutboxStore(metaStore))
					publisher.Log = func(event string, kv ...any) {
						lg.Warn("memory outbox publisher", append([]any{"event", event}, kv...)...)
					}
					go publisher.Run(ctx)
					lg.Info("memory outbox publisher started", "interval", gateway.DefaultPublishInterval)
					// Export-job worker (design 1412-02 L158): claims pending
					// jobs FIFO, exports the anchor's live entries through the
					// content backend, uploads the blob and commits
					// running -> done + memory_exports + storage_refs +
					// memory.export.done in one meta transaction; failures
					// mark the job failed + memory.export.failed.
					if exportJobs != nil {
						exportWorker := gateway.NewExportWorker(exportJobs, backend, exportUp)
						exportWorker.Log = func(event string, kv ...any) {
							lg.Info("memory export worker", append([]any{"event", event}, kv...)...)
						}
						go exportWorker.Run(ctx)
						lg.Info("memory export worker started", "interval", gateway.DefaultExportInterval)
						// Export-blob GC worker (design 1412-02 L158 + §5.5
						// L270: storage_refs is the single reference source;
						// a blob is deleted only at refcount 0). Sweeps the
						// memory-exports/ prefix once at startup and every
						// minute; young objects (under the grace window) and
						// any pass with a list/count error delete nothing.
						gcWorker := gateway.NewGCWorker(metaStore, memoryExportUploader{store: exportStore})
						gcWorker.Log = func(event string, kv ...any) {
							lg.Info("memory export GC worker", append([]any{"event", event}, kv...)...)
						}
						go gcWorker.Run(ctx)
						lg.Info("memory export GC worker started", "interval", gateway.DefaultGCInterval)
					}
				}
			}
		}
	}
	if cfg.PowerContextProxyEnabled {
		if anchorStore == nil {
			lg.Warn("refusing to mount PowerContext proxy", "reason", "proxy enabled but the anchor registry (ops schema) is unavailable")
		} else {
			pcProxy := &powercontext.Proxy{
				Socket: cfg.PowerContextSocket, ScopeGuard: anchorStore,
				ActorScopes: anchorStore, RequireActor: cfg.PowerContextRequireActor,
			}
			api.Mount("/internal/v1/mem/", internalAuth(pcProxy.Handler()))
		}
	}

	// ReMe per-agent service manager (design 1412-02 §5 + doc 10): one ReMe
	// process per agent, supervised inside the service. ReMe serves plain TCP
	// HTTP (not the kernel supervisor's UDS-only module protocol), so this
	// package owns the process loop with supervisor-like semantics (spawn,
	// /openapi.json + ReMe-challenge readiness probe — main has no
	// /version route — bounded crash restart, graceful stop). The
	// manager-side proxy at /internal/v1/reme/<agentID>/... injects the
	// per-agent REME_API_TOKEN; the durable per-agent wiring lives in
	// ops.reme_agent_config (migrations/ops 0040) so the controller can
	// replay it on worker (re)creation without manual re-injection.
	if remeEnabled := os.Getenv("AGENTTEAMS_SERVICE_REME_ENABLED"); remeEnabled == "true" || remeEnabled == "1" {
		if pools.Ops == nil {
			lg.Warn("reme service manager disabled", "reason", "ops schema pool unavailable")
		} else {
			remeStore := reme.NewMySQL(pools.Ops)
			remeVenv := os.Getenv("AGENTTEAMS_SERVICE_REME_VENV")
			remeWSRoot := os.Getenv("AGENTTEAMS_SERVICE_REME_WORKSPACE_ROOT")
			if remeWSRoot == "" {
				remeWSRoot = "/data/reme"
			}
			remeBasePort, _ := strconv.Atoi(os.Getenv("AGENTTEAMS_SERVICE_REME_BASE_PORT"))
			remeMaxAgents, _ := strconv.Atoi(os.Getenv("AGENTTEAMS_SERVICE_REME_MAX_AGENTS"))
			remeIdleSecs, _ := strconv.Atoi(os.Getenv("AGENTTEAMS_SERVICE_REME_IDLE_SECONDS"))
			if remeVenv == "" {
				lg.Warn("reme service manager mounted but AGENTTEAMS_SERVICE_REME_VENV is unset; activation will fail until it is set")
			}
			remeMgr := reme.NewManager(remeStore, reme.Config{
				VenvBin:       filepath.Join(remeVenv, "bin", "reme"),
				WorkspaceRoot: remeWSRoot,
				BasePort:      remeBasePort,
				MaxAgents:     remeMaxAgents,
				IdleSeconds:   remeIdleSecs,
			}, lg)
			// Workspace ↔ object-store seam (doc 10 §7): the same syncer
			// pushes memory/ + digest/ markdown to S3 for the KB agent indexer
			// and restores an empty workspace from S3 before a process starts.
			var wsSyncer *reme.WorkspaceSyncer
			if s3, _, ok := knowledgeS3FromEnv(lg, "reme workspace store"); ok {
				wsSyncer = reme.NewWorkspaceSyncer(remeStore, remeWorkspaceObjectStore{s3},
					os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_STORAGE_PREFIX"), lg)
				remeMgr.Hydrator = wsSyncer
			}
			// Restore durable running rows after a service restart (processes
			// are not durable; rows are).
			remeMgr.Recover(ctx)
			remeHandler := &reme.Handler{Manager: remeMgr}
			api.Mount("POST /internal/v1/reme/agents/{agentID}", internalAuth(http.HandlerFunc(remeHandler.ProvisionHTTP)))
			api.Mount("GET /internal/v1/reme/agents/{agentID}", internalAuth(http.HandlerFunc(remeHandler.GetHTTP)))
			// Note: Go 1.22+ ServeMux wildcard segments must end the path
			// segment, so the verb lives in its own segment (/activate,
			// /reclaim), not as a ":verb" suffix.
			api.Mount("POST /internal/v1/reme/agents/{agentID}/activate", internalAuth(http.HandlerFunc(remeHandler.ActivateHTTP)))
			api.Mount("POST /internal/v1/reme/agents/{agentID}/reclaim", internalAuth(http.HandlerFunc(remeHandler.ReclaimHTTP)))
			api.Mount("GET /internal/v1/reme/agents", internalAuth(http.HandlerFunc(remeHandler.ListHTTP)))
			// Transparent proxy for everything else under the prefix (jobs,
			// /mcp streamable HTTP, static web). Authenticated inside the
			// proxy with the per-agent REME_API_TOKEN (the DSH reme-memory
			// plugin sends it as a Bearer token), NOT the service internal
			// token; the management routes above stay behind internalAuth.
			api.Mount("/internal/v1/reme/", reme.NewProxy(remeMgr).Handler())
			// Idle-reclaim sweep: every 60s stop running agents idle past the
			// threshold (workspace + row stay; :activate restores).
			go func() {
				ticker := time.NewTicker(60 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						if ids := remeMgr.ReclaimIdle(context.Background()); len(ids) > 0 {
							lg.Info("reme idle reclaim", "agents", strings.Join(ids, ","))
						}
					}
				}
			}()
			// Workspace → object-store sync (doc 10 §7): mirror each agent's
			// memory/ + digest/ markdown into the shared object store so the
			// KB agent indexer can project it into the agent:<owner> scope.
			if wsSyncer != nil {
				go func() {
					ticker := time.NewTicker(60 * time.Second)
					defer ticker.Stop()
					for {
						if n, err := wsSyncer.SyncOnce(ctx); err != nil {
							lg.Warn("reme workspace sync pass failed", "error", err)
						} else if n > 0 {
							lg.Info("reme workspace sync uploaded", "objects", n)
						}
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
						}
					}
				}()
			}
			lg.Info("reme service manager mounted", "venv", remeVenv, "workspace_root", remeWSRoot,
				"base_port", remeBasePort, "max_agents", remeMaxAgents, "idle_seconds", remeIdleSecs)
		}
	}

	// Public face: every native route resolves the caller through the
	// controller token-review cache, so handlers only see an
	// authenticated identity.
	authed := identity.Middleware(reviews)
	api.Mount("POST /api/v1/workers", authed(handler.CreateHTTP()))
	api.Mount("GET /api/v1/workers", authed(handler.ListHTTP()))
	api.Mount("GET /api/v1/workers/{name}", authed(handler.GetHTTP()))
	api.Mount("GET /api/v1/managers", authed(handler.ListManagersHTTP()))
	api.Mount("GET /api/v1/managers/{name}", authed(handler.GetManagerHTTP()))
	api.Mount("POST /api/v1/managers", authed(handler.CreateManagerHTTP()))
	api.Mount("PUT /api/v1/managers/{name}", authed(handler.UpdateManagerHTTP()))
	api.Mount("DELETE /api/v1/managers/{name}", authed(handler.DeleteManagersHTTP()))
	// R2-2 read-only teams (native; writes stay on the controller in R1/R2-2).
	api.Mount("GET /api/v1/teams", authed(handler.ListTeamsHTTP()))
	api.Mount("GET /api/v1/teams/{name}", authed(handler.GetTeamHTTP()))
	api.Mount("GET /api/v1/humans", authed(handler.ListHumansHTTP()))
	api.Mount("GET /api/v1/humans/{name}", authed(handler.GetHumanHTTP()))
	api.Mount("GET /api/v1/model-access-tables", authed(handler.ListModelAccessTablesHTTP()))
	api.Mount("GET /api/v1/model-access-tables/{name}", authed(handler.GetModelAccessTableHTTP()))
	api.Mount("POST /api/v1/model-access-tables", authed(handler.CreateModelAccessTableHTTP()))
	api.Mount("PUT /api/v1/model-access-tables/{name}", authed(handler.UpdateModelAccessTableHTTP()))
	api.Mount("DELETE /api/v1/model-access-tables/{name}", authed(handler.DeleteModelAccessTableHTTP()))
	api.Mount("POST /api/v1/humans", authed(handler.CreateHumanHTTP()))
	api.Mount("PUT /api/v1/humans/{name}", authed(handler.UpdateHumanHTTP()))
	api.Mount("PUT /api/v1/humans/{name}/quota", authed(handler.UpdateHumanQuotaHTTP()))
	api.Mount("DELETE /api/v1/humans/{name}", authed(handler.DeleteHumanHTTP()))
	api.Mount("POST /api/v1/teams", authed(handler.CreateTeamHTTP()))
	api.Mount("PUT /api/v1/teams/{name}", authed(handler.UpdateTeamHTTP()))
	api.Mount("DELETE /api/v1/teams/{name}", authed(handler.DeleteTeamHTTP()))
	// Read-through refresh is intentionally not wired: Manager, Human and
	// Team can be served after the controller read cutover, where calling the
	// controller public endpoint would loop back into the service. Projection
	// import and write-through keep the read models current instead.
	// = A1: PUT/DELETE keep the controller as write authority and are
	// forwarded byte-for-byte; the service mirrors the outcome into
	// res.workers (write-through / status-code rule).
	api.Mount("PUT /api/v1/workers/{name}", authed(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := identity.FromContext(r.Context())
		if caller != nil && caller.CanManageEnv() {
			handler.UpdateWorkerAdminHTTP().ServeHTTP(w, r)
			return
		}
		proxy.UpdateHTTP().ServeHTTP(w, r)
	})))
	api.Mount("DELETE /api/v1/workers/{name}", authed(handler.DeleteHTTP()))
	// Knowledge API: the six frozen /api/v1/knowledge routes behind the same
	// Entry/api identity middleware as every other public route. Source
	// selection is the deployment seam (see knowledgeSourceFromEnv): fixture
	// JSON, the ops-schema DB projection (PC/ReMe indexer) when the ops pool
	// is configured, or the honest 503 "not wired" otherwise.
	knowledgeSource := knowledgeSourceFromEnv(lg, cfg, pools.Ops)
	knowledgeHandler := &knowledge.Handler{
		Source: knowledgeSource,
		Log:    lg.With("component", "knowledge"),
	}
	if dbSource, ok := knowledgeSource.(*knowledge.DBSource); ok {
		markKnowledgeScopeDirty = dbSource.MarkScopeDirty
		// Agent memory writes (QwenPaw/ReMe) already land in object storage;
		// this background projection makes them visible as KB/KG scopes.
		go dbSource.RunAgentIndexer(context.Background(), 2*time.Minute, lg.With("component", "knowledge"))
		// PowerContext memory writes register human/team/project anchors and
		// artifacts; project them without a manual reindex.
		go dbSource.RunPCIndexer(context.Background(), 2*time.Minute, lg.With("component", "knowledge"))
		// Nightly full rebuild (design 1412-02 §5.5): the TTL read path keeps
		// active scopes fresh; this catches up every scope once a day.
		go dbSource.RunNightlyRebuild(context.Background(), 3, lg.With("component", "knowledge"))
	}
	api.Mount("GET /api/v1/knowledge/scopes", authed(knowledgeHandler.ScopesHTTP()))
	api.Mount("GET /api/v1/knowledge/{scope}/tree", authed(knowledgeHandler.TreeHTTP()))
	api.Mount("GET /api/v1/knowledge/{scope}/graph", authed(knowledgeHandler.GraphHTTP()))
	api.Mount("GET /api/v1/knowledge/{scope}/content", authed(knowledgeHandler.ContentHTTP()))
	api.Mount("GET /api/v1/knowledge/{scope}/search", authed(knowledgeHandler.SearchHTTP()))
	api.Mount("POST /api/v1/knowledge/{scope}/reindex", authed(knowledgeHandler.ReindexHTTP()))
	// Model catalog (ATHP-MODEL): read-only platform templates plus registered
	// (gateway provider, model) descriptors. The public face is authenticated
	// by the same identity middleware; the controller forwards its internal
	// face with signed claims.
	modelCatalogHandler := &modelcatalog.Handler{
		Store: modelcatalog.NewStore(pools.Ops),
		Log:   lg.With("component", "model-catalog"),
	}
	api.Mount("GET "+modelcatalog.RoutePrefix, authed(modelCatalogHandler.ListHTTP()))
	// Controller → service observation writeback: shared bearer +
	// RFC3339 timestamp inside the ±5min replay window + request id.
	api.Mount("POST /internal/v1/workers/status",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, status.ReceiveHTTP()))
	// Controller → service resource projection: shared bearer + RFC3339
	// timestamp inside the replay window + request id. The handler enforces
	// its own 4 MiB batch cap, so the kernel exempts this exact path above.
	api.Mount("POST "+resources.ProjectionImportPath,
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, resourceImport.ReceiveHTTP()))
	// R3-2 P1: controller /api/v1/status counts come from the service
	// instead of CR Lists (same internal bearer + replay guard).
	statusCounts := &resources.StatusCountsHandler{Store: store}
	api.Mount("GET /internal/v1/status/counts",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, statusCounts.CountsHTTP()))
	// R3-2 P4 (0.5c S1): the controller ServiceReconcileDriver polls the
	// snapshot and dispatches change intents into ops.outbox.
	reconcileSnapshot := &resources.ReconcileSnapshotHandler{Store: store}
	api.Mount("GET /internal/v1/reconcile/snapshot",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, reconcileSnapshot.SnapshotHTTP()))
	reconcileIntents := &resources.ReconcileIntentHandler{DB: pools.Ops}
	api.Mount("POST /internal/v1/reconcile/intents",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, reconcileIntents.IntentHTTP()))
	// R3-2 P5: controller hidden reads (workers/teams/humans/managers)
	// read res.* through this internal face instead of CR Gets/Lists.
	internalRead := &resources.InternalReadHandler{Store: store}
	api.Mount("GET /internal/v1/resources/{kind}",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, internalRead.GetHTTP()))
	api.Mount("GET /internal/v1/resources/{kind}/{name}",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, internalRead.GetHTTP()))
	// R3-2 P3 (0.5b): controller authentication via service subject
	// tokens (at1.). The codec is built only when AGENTTEAMS_SERVICE_AUTH_SECRET
	// is set; without it the handler returns 503 and the controller must
	// not select AGENTTEAMS_AUTH_BACKEND=service.
	identityHandler := &identitymod.Handler{}
	if codec, err := identitymod.NewCodec(cfg.AuthSecret); err == nil {
		identityHandler.Codec = codec
	}
	api.Mount("POST /internal/v1/identity/verify",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, identityHandler.VerifyHTTP()))
	api.Mount("POST /internal/v1/identity/token",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, identityHandler.IssueHTTP()))
	// R3-1 controller -> service ModelAccessTable read: the controller's
	// indirect grant resolution (model-access preview, Human write validation,
	// worker/CLI model checks) reads the same res.model_access_tables rows the
	// public CRUD routes own, behind the shared internal bearer + replay
	// window. Exact pattern, so it beats the /internal/v1/ subtree mount.
	matInternal := &resources.ModelAccessTableInternalHandler{Store: store}
	api.Mount("GET /internal/v1/model-access-tables",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, matInternal.ListHTTP()))
	api.Mount("GET /internal/v1/model-access-tables/{name}",
		httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, matInternal.GetHTTP()))
	// R3 native ExternalAgent: the controller persists EA documents here when
	// AGENTTEAMS_EXTERNAL_AGENT_BACKEND=service. Same shared-bearer +
	// replay-window guard as the other controller -> service internal routes.
	externalAgentHandler := &resources.ExternalAgentHandler{Store: store, Log: lg.With("component", "external-agents")}
	externalAgentMux := http.NewServeMux()
	externalAgentHandler.Register(externalAgentMux)
	for _, route := range resources.ExternalAgentRoutes {
		api.Mount(route.Method+" "+route.Pattern,
			httpapi.InternalAuth(cfg.InternalToken, config.ReplayWindow, nil, externalAgentMux))
	}

	// Module internal faces: the controller gateway forwards task calls
	// with the shared bearer and HMAC claims; config namespaces share the
	// same guard. The subtree mount is safe next to the exact
	// /internal/v1/workers/status pattern (ServeMux prefers the more
	// specific pattern).
	// The internal mux also exists for the MFGraph proxy when neither the task
	// nor the config module is configured: the proxy still needs the bearer +
	// claims guards and the subtree mount.
	verifier := &task.ClaimsVerifier{Audience: cfg.ClaimsAudience, Secret: cfg.ClaimsSecret, Previous: cfg.ClaimsSecretPrevious, V0Disabled: cfg.ClaimsV0Disabled}
	verifier.Deny = claimsDenyAuditor(pools.Res, lg.With("component", "audit"))
	// The model-catalog controller face exists independently of the task/
	// config/MFGraph subtree; it uses the same bearer + signed-claims guard.
	api.Mount("GET "+modelcatalog.InternalRoutePrefix,
		task.BearerGuard(cfg.InternalToken, writeGate.Middleware(verifier.Middleware(internalClaimsIdentity(modelCatalogHandler.ListHTTP())))))
	if pools.Work != nil || pools.Cfg != nil || cfg.MFGraphEnabled || pools.Ops != nil {
		internalMux := http.NewServeMux()
		// Controller-gateway knowledge face: same handlers as the public API,
		// mounted behind the internal bearer + HMAC claims guard. The patterns are
		// more specific than the module /internal/v1/ subtree and keep working in
		// both in-process and supervised task-module modes.
		internalMux.Handle("GET /internal/v1/knowledge/scopes", internalClaimsIdentity(knowledgeHandler.ScopesHTTP()))
		internalMux.Handle("GET /internal/v1/knowledge/{scope}/tree", internalClaimsIdentity(knowledgeHandler.TreeHTTP()))
		internalMux.Handle("GET /internal/v1/knowledge/{scope}/graph", internalClaimsIdentity(knowledgeHandler.GraphHTTP()))
		internalMux.Handle("GET /internal/v1/knowledge/{scope}/content", internalClaimsIdentity(knowledgeHandler.ContentHTTP()))
		internalMux.Handle("GET /internal/v1/knowledge/{scope}/search", internalClaimsIdentity(knowledgeHandler.SearchHTTP()))
		internalMux.Handle("POST /internal/v1/knowledge/{scope}/reindex", internalClaimsIdentity(knowledgeHandler.ReindexHTTP()))
		internalMux.Handle("GET /internal/v1/workers/{name}/uid", internalClaimsIdentity(handler.WorkerUIDHTTP()))
		if pools.Work != nil {
			taskStore := task.NewStore(pools.Work)
			taskStore.Ops = pools.Ops
			// L1 rooms endpoint: the res.project_rooms bindings live in the
			// resources schema.
			taskStore.Res = pools.Res
			if cfg.ResDSN != "" {
				if schema, serr := db.SchemaOf(cfg.ResDSN); serr == nil {
					taskStore.ResSchema = schema
				}
			}
			if pools.Cfg != nil {
				// config.policy enforcement (quota + approval) for in-process
				// task routes.
				taskStore.Policies = &policy.Quota{DB: pools.Cfg}
				taskStore.ApprovalPolicies = &policy.Approval{DB: pools.Cfg}
				taskStore.Allowlists = &policy.Allowlist{DB: pools.Cfg}
			}
			if cfg.TaskForgeSupervised {
				token := bootToken()
				sup := supervisorOrCreate()
				spec := taskforgeModuleSpec(cfg.TaskForgeBin, cfg.ModuleSocketDir, token, cfg.LogLevel, cfg.WorkDSN, cfg.OpsDSN, cfg.CfgDSN, cfg.ResDSN, cfg.ProtocolEnforce)
				// U5-2: fail with an exact diagnostic when the binary is not
				// on PATH / not at the configured path; routes stay 503.
				if _, lerr := exec.LookPath(cfg.TaskForgeBin); lerr != nil {
					lg.Error("taskforge binary not found; module routes return 503", "bin", cfg.TaskForgeBin, "err", lerr)
				} else if err := sup.Start(ctx, spec); err != nil {
					lg.Error("taskforge supervised start failed; module routes return 503", "err", err)
				}
				// A3 health-to-process: on a taskforge activation, restart the
				// supervised process on the new bytes and wait for readiness.
				processProbe = func(pctx context.Context, moduleID string) (bool, string) {
					if moduleID != "taskforge" {
						return true, ""
					}
					if err := sup.Restart(pctx, "taskforge"); err != nil {
						return false, "restart: " + err.Error()
					}
					st, ok := sup.Status("taskforge")
					if !ok {
						return false, "process not found after restart"
					}
					if st.State != supervisor.StateHealthy {
						return false, "state=" + string(st.State) + " last_error=" + st.LastError
					}
					return true, ""
				}
				inject := func(out *http.Request) {
					task.InjectVerifiedHeaders(out)
					out.Header.Set("X-Atf-Internal-Token", token)
				}
				moduleProxyMounts = append(moduleProxyMounts, "/internal/v1/")
				internalMux.Handle("/internal/v1/", sup.ProxyWithLimits("taskforge", inject, moduleLimits))
				lg.Info("taskforge supervised (UDS)", "socket", spec.SocketPath)
			} else {
				taskHandler := &task.Handler{Store: taskStore, Log: lg.With("component", "task"), ACL: task.NewACLEvaluator(taskStore), ProtocolEnforce: cfg.ProtocolEnforce}
				taskHandler.RegisterAt(internalMux, "/internal/v1")
			}
			// Controller-facing direct-human project-room invite targets use
			// the kernel's InternalAuth mount instead of the claims-guarded
			// module internal mux (the controller projector carries the
			// shared bearer, timestamp and request id, not HMAC claims).
			api.Mount("GET "+task.ProjectRoomInvitesPath,
				internalAuth((&task.ProjectRoomInvitesHandler{Store: taskStore}).ListHTTP()))
			api.Mount("GET "+task.ProjectRoomAccessPath,
				internalAuth((&task.ProjectRoomAccessHandler{Store: taskStore}).ListHTTP()))
			if pools.Ops != nil {
				notifyHandler := &notify.Handler{Store: &notify.Store{DB: pools.Ops}, Log: lg.With("component", "notify")}
				notifyHandler.RegisterAt(internalMux, "/internal/v1")
			}
			if cfg.SchedulerEnabled {
				// One lease store for the three single-writer roles; holders mirror
				// the per-role scopes so shutdown can release exactly what we hold.
				roleLeases := &lease.Store{DB: pools.Ops}
				roleHolders := map[string]string{
					lease.ScopeTaskForgeScheduler: cfg.ServiceID,
					lease.ScopeTaskForgeScanner:   cfg.ServiceID + "-scanner",
					lease.ScopeTaskForgeNotify:    cfg.ServiceID + "-notify",
				}
				shutdownHooks = append(shutdownHooks, func(sctx context.Context) {
					for scope, holder := range roleHolders {
						if err := roleLeases.Release(sctx, scope, holder); err != nil {
							lg.Warn("role lease release", "scope", scope, "err", err)
						}
					}
				})
				sched := task.NewScheduler(taskStore, roleLeases)
				sched.Holder = cfg.ServiceID
				if cfg.SchedulerInterval > 0 {
					sched.Interval = cfg.SchedulerInterval
				}
				if cfg.SchedulerGrace > 0 {
					sched.Grace = cfg.SchedulerGrace
				}
				scanner := task.NewScanner(taskStore, roleLeases)
				scanner.Holder = cfg.ServiceID + "-scanner"
				scanner.Interval = cfg.SchedulerInterval
				// A3: freeze background work while a module activation holds the
				// global upgrade lease (the HTTP write gate already returns 503).
				paused := func(pctx context.Context) bool {
					held, err := db.UpgradeLeaseHeld(pctx, pools.Ops)
					if err != nil {
						lg.Warn("upgrade lease probe", "err", err)
						return false
					}
					return held
				}
				sched.Paused = paused
				scanner.Paused = paused
				go task.RunWorker(ctx, sched, scanner, cfg.SchedulerInterval)
				publisher := &notify.Publisher{
					Work: pools.Work, Ops: pools.Ops,
					Leases: roleLeases, Holder: cfg.ServiceID + "-notify",
					Paused: paused,
					Channels: map[string]notify.Channel{
						"webhook": &notify.WebhookChannel{},
						"log":     &notify.LogChannel{Log: lg.With("component", "notify")},
					},
					Log:            lg.With("component", "notify"),
					DefaultChannel: cfg.NotifyDefaultChannel, DefaultTarget: cfg.NotifyDefaultTarget,
				}
				go publisher.Run(ctx, cfg.SchedulerInterval)
				lg.Info("task scheduler/scanner started", "holder", sched.Holder, "interval", sched.Interval, "grace", sched.Grace)
			}
		}
		// MFGraph module internal proxy : the bearer + claims guards wrap
		// the whole internal mux below, so only a controller-gateway call with
		// verified claims reaches this proxy; the supervisor strips any
		// client-supplied identity/token headers before the inject hook adds
		// the verified claims and the module internal token.
		if mfgraphRuntime != nil {
			moduleProxyMounts = append(moduleProxyMounts, "/internal/v1/mfgraph/")
			mountMFGraphInternal(internalMux, mfgraphRuntime, moduleLimits)
			lg.Info("mfgraph module proxy mounted", "prefix", "/internal/v1/mfgraph/")
		}
		if modulesSup != nil && !modulesStatusMounted {
			internalMux.HandleFunc("GET /internal/v1/modules", modulesSup.StatusHandler())
			modulesStatusMounted = true
		}
		if mfgraphRuntime != nil && pools.Ops != nil {
			internalMux.HandleFunc("GET /internal/v1/modules/mfgraph/events", (&mfgraphEventsHandler{db: pools.Ops}).ServeHTTP)
			lg.Info("mfgraph module events endpoint mounted", "path", "GET /internal/v1/modules/mfgraph/events")
		}
		// Memory outbox cursor: same internal-mux gating as the mfgraph events
		// endpoint. Platform memory metadata lives in ops (D127); the mem
		// schema belongs to PowerContext.
		if pools.Ops != nil {
			internalMux.HandleFunc("GET /internal/v1/modules/memory/events", (&gateway.EventsHandler{DB: pools.Ops}).ServeHTTP)
			lg.Info("memory events endpoint mounted", "path", "GET /internal/v1/modules/memory/events")
		}
		if pools.Cfg != nil {
			cfgHandler := &cfgmod.Handler{Store: cfgmod.NewStore(pools.Cfg)}
			cfgHandler.RegisterAt(internalMux, "/internal/v1/config")
		}
		guarded := task.BearerGuard(cfg.InternalToken, writeGate.Middleware(verifier.Middleware(internalMux)))
		api.Mount("/internal/v1/", guarded)
	}

	// Operation catalog (single source for HTTP/CLI/Skill).
	if cfg.InternalToken != "" {
		api.Mount("GET /internal/v1/operations", task.BearerGuard(cfg.InternalToken, http.HandlerFunc(operations.ServeHTTP)))
	}

	// Kernel module manager face (24/55): the controller triggers, the
	// kernel executes install/activate/rollback. Without an internal token
	// the endpoints are not exposed.
	if cfg.ModulesEnabled {
		if cfg.InternalToken == "" {
			lg.Warn("modules enabled without internal token; module endpoints not mounted")
		} else {
			// mgr was built above (with the recorder/trusted key) when this flag
			// or MFGraph is enabled: both share one manager and install root, so
			// a controller activation is the same operation for every module.
			up := module.NewUpgrader(mgr)
			up.StopWrites = writeGate.Set
			// A3: logical bundle backup before migrations/activation. The root is
			// configurable (object-store backups stay a deployment concern).
			backupRoot := os.Getenv("AGENTTEAMS_MODULES_BACKUP_DIR")
			if backupRoot == "" {
				backupRoot = filepath.Join(cfg.ModulesDir, "backups")
			}
			if backupRoot != "" {
				// A3: bundle backup before migrations/activation. The root is a
				// deployment-provided object-store mount point; archive + sha256
				// sidecar let external sync tooling verify the synced object.
				up.Backup = func(ctx context.Context, moduleID, version string) error {
					_, err := mgr.ArchiveBackup(ctx, moduleID, version, backupRoot)
					return err
				}
			}
			// A3 health-to-process: restart the module process onto the activated
			// bundle, then judge health (registry modules are also checked through
			// Module.Health by the gate). PowerContext activation points the module
			// at <modules>/powercontext/<version> and restarts the adapter.
			healthProbe := module.ProcessProbe(func(pctx context.Context, moduleID string) (bool, string) {
				// an mfgraph activation restarts the supervised process on
				// the new version directory and waits for its manifest-declared
				// readiness before the symlink switch is accepted.
				if moduleID == mfgraph.ModuleID && mfgraphRuntime != nil {
					return mfgraphRuntime.Restart(pctx)
				}
				if moduleID == "powercontext" && pcModule != nil {
					current, err := mgr.Current("powercontext")
					if err != nil || current == "" {
						return false, "no active powercontext bundle: " + errString(err)
					}
					pcDir := filepath.Join(cfg.ModulesDir, "powercontext", current)
					pcModule.SetDir(pcDir)
					if python, err := powercontext.EnsureVenv(pcDir, pcModule.Python); err != nil {
						return false, "powercontext venv: " + err.Error()
					} else if python != pcModule.Python {
						pcModule.SetPython(python)
					}
					if err := pcModule.Stop(pctx); err != nil {
						return false, "powercontext stop: " + err.Error()
					}
					if err := pcModule.Start(pctx); err != nil {
						return false, "powercontext start: " + err.Error()
					}
					if detail := waitForPCHealthy(pctx, pcModule, 45*time.Second); detail != "" {
						return false, "powercontext health: " + detail
					}
					return true, ""
				}
				if processProbe != nil {
					return processProbe(pctx, moduleID)
				}
				return true, ""
			})
			up.Health = module.HealthGate(reg, healthProbe)
			if pools.Ops != nil {
				holder := cfg.ServiceID
				up.Lease = func(ctx context.Context) (func(), error) {
					return db.AcquireUpgradeLease(ctx, pools.Ops, holder, module.UpgradeLeaseTTL)
				}
			}
			su := &selfupdate.Handler{Manager: mgr, Upgrader: up, Log: lg.With("component", "selfupdate")}
			guard := func(h http.Handler) http.Handler { return task.BearerGuard(cfg.InternalToken, h) }
			api.Mount("POST /internal/v1/self/update", guard(http.HandlerFunc(su.Update)))
			api.Mount("GET /internal/v1/self/modules", guard(http.HandlerFunc(su.Modules)))
			api.Mount("POST /internal/v1/self/rollback", guard(http.HandlerFunc(su.Rollback)))
			lg.Info("module manager enabled", "root", cfg.ModulesDir)
		}
	}

	tcpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Default is 1 MiB of headers; worker requests carry a bearer token
		// and small custom headers, so 64 KiB is already generous.
		MaxHeaderBytes: 64 << 10,
	}
	var udsSrv *uds.Server
	if cfg.UDS != "" {
		udsSrv = uds.New(cfg.UDS, api.HealthHandler(), lg.With("component", "uds"))
		if err := udsSrv.Listen(); err != nil {
			lg.Error("uds listen", "err", err)
			return 1
		}
		go udsSrv.Serve()
	}

	// The outbox dispatcher is the only writer of provision/deprovision
	// deliveries. Run it on a child context so shutdown can stop it even on
	// the listen-error path.
	// Expired idempotency rows ride the dispatcher cadence: same
	// process, same interval, no separate scheduler.
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			if n, err := idemStore.DeleteExpired(ctx); err != nil {
				lg.Warn("idempotency cleanup failed", "err", err)
			} else if n > 0 {
				lg.Info("idempotency rows expired", "rows", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	dispCtx, cancelDispatcher := context.WithCancel(ctx)
	defer cancelDispatcher()
	dispDone := make(chan struct{})
	go func() {
		defer close(dispDone)
		dispatcher.Run(dispCtx)
	}()

	// MFGraph ops.module_outbox minimum publisher : pending -> published
	// with a runtime lease as the single-writer guard. Only runs when the
	// deployment explicitly enables it (AGENTTEAMS_SERVICE_MFGRAPH_PUBLISHER_ENABLED).
	var cancelModulePublisher context.CancelFunc
	var modulePublisherDone chan struct{}
	if cfg.MFGraphPublisherEnabled {
		if pools.Ops == nil {
			lg.Error("module outbox publisher enabled without an ops pool")
			return 1
		}
		holder := cfg.ServiceID + "-module-outbox"
		leases := &lease.Store{DB: pools.Ops}
		pub := &outbox.ModulePublisher{
			DB: pools.Ops, Lease: leases, LeaseHolder: holder,
			Module:   outbox.ModuleOutboxEventModule,
			Interval: cfg.MFGraphPublishInterval,
			Log:      lg.With("component", "module-outbox"),
			Sink:     &outbox.LogModuleEventSink{Log: lg.With("component", "module-outbox-event")},
		}
		shutdownHooks = append(shutdownHooks, func(sctx context.Context) {
			if err := leases.Release(sctx, outbox.ModuleOutboxLeaseScope, holder); err != nil {
				lg.Warn("module outbox lease release", "err", err)
			}
		})
		var pubCtx context.Context
		pubCtx, cancelModulePublisher = context.WithCancel(ctx)
		modulePublisherDone = make(chan struct{})
		go func() {
			defer close(modulePublisherDone)
			pub.Run(pubCtx)
		}()
		lg.Info("module outbox publisher started", "module", outbox.ModuleOutboxEventModule, "interval", cfg.MFGraphPublishInterval)
	}

	listenErr := make(chan error, 1)
	go func() {
		if err := tcpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			listenErr <- err
		}
	}()

	lg.Info("service started",
		"service_id", cfg.ServiceID,
		"listen", cfg.ListenAddr,
		"uds", cfg.UDS,
		"controller", cfg.ControllerURL)

	// Graceful shutdown: HTTP faces first, then modules in reverse,
	// then the DB pools (deferred). Bounded by ShutdownTimeout.
	shutdown := func() {
		sctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if err := tcpSrv.Shutdown(sctx); err != nil {
			lg.Warn("http shutdown incomplete (forced)", "err", err)
		}
		if udsSrv != nil {
			if err := udsSrv.Shutdown(sctx); err != nil {
				lg.Warn("uds shutdown incomplete (forced)", "err", err)
			}
		}
		if err := reg.StopAll(sctx); err != nil {
			lg.Warn("module stop", "err", err)
		}
		cancelDispatcher()
		select {
		case <-dispDone:
		case <-time.After(2 * time.Second):
			lg.Warn("outbox dispatcher did not stop in time")
		}
		if cancelModulePublisher != nil {
			cancelModulePublisher()
			select {
			case <-modulePublisherDone:
			case <-time.After(2 * time.Second):
				lg.Warn("module outbox publisher did not stop in time")
			}
		}
		for _, hook := range shutdownHooks {
			hook(sctx)
		}
	}

	code := 0
	select {
	case <-ctx.Done():
		lg.Info("shutdown signal received", "timeout", cfg.ShutdownTimeout)
	case err := <-listenErr:
		lg.Error("http server failed", "err", err)
		code = 1
	}
	shutdown()
	lg.Info("service stopped")
	return code
}

// denyAuditor persists handler rejections (4xx/5xx decisions) to
// ops.audit_events (every decision is auditable). It is best-effort:
// an audit failure is logged but never changes the client-visible response.
type denyAuditor struct {
	db  *sql.DB
	log *slog.Logger
}

func (d *denyAuditor) Deny(ctx context.Context, meta *resources.AuditMeta, code, reason string) error {
	if meta == nil {
		meta = &resources.AuditMeta{}
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		d.log.Warn("audit deny: begin", "err", err)
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := audit.Record(ctx, tx, audit.Event{
		RequestID:       meta.RequestID,
		ActorType:       meta.ActorType,
		ActorID:         meta.ActorID,
		OnBehalfOfType:  meta.OnBehalfOfType,
		OnBehalfOfID:    meta.OnBehalfOfID,
		TeamUID:         meta.TeamUID,
		ProjectUID:      meta.ProjectUID,
		TaskID:          meta.TaskID,
		Action:          meta.Action,
		Decision:        "deny",
		DenyReason:      truncate(reason+" ("+code+")", 255),
		TokenJTI:        meta.TokenJTI,
		Client:          meta.Client,
		ResourceVersion: meta.ResourceVersion,
	}, time.Now().UTC()); err != nil {
		d.log.Warn("audit deny: record", "err", err)
		return err
	}
	return tx.Commit()
}

// parseObservedTime parses the controller's RFC3339 status timestamps; an
// empty or malformed value is "not reported" (nil).
func parseObservedTime(raw string) *time.Time {
	if raw == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil
	}
	return &t
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

// noopModule proves the module lifecycle chain end-to-end: R1 registers
// only a noop module.
type noopModule struct{ id string }

func (m *noopModule) ID() string                      { return m.id }
func (m *noopModule) Init(ctx context.Context) error  { return nil }
func (m *noopModule) Start(ctx context.Context) error { return nil }
func (m *noopModule) Stop(ctx context.Context) error  { return nil }
func (m *noopModule) Health(ctx context.Context) module.Health {
	return module.Health{Status: module.StatusOK}
}

// claimsDenyAuditor records a failed claims verification in
// ops.audit_events. It is best effort: an audit failure is logged and
// never changes the 401 the client sees.
func claimsDenyAuditor(db *sql.DB, log *slog.Logger) func(context.Context, *http.Request, error) {
	return func(ctx context.Context, r *http.Request, verifyErr error) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			log.Warn("claims deny audit: begin", "err", err)
			return
		}
		defer func() { _ = tx.Rollback() }()
		meta := audit.Event{
			RequestID: r.Header.Get("X-Request-Id"), ActorType: r.Header.Get("X-Atf-Actor-Type"),
			ActorID: r.Header.Get("X-Atf-Actor"), Action: "auth.claims", Decision: "deny",
			DenyReason: verifyErr.Error(), TokenJTI: r.Header.Get("X-Atf-Token-Jti"),
			Client: r.UserAgent(),
		}
		if err := audit.Record(ctx, tx, meta, time.Now().UTC()); err != nil {
			log.Warn("claims deny audit: record", "err", err)
			return
		}
		if err := tx.Commit(); err != nil {
			log.Warn("claims deny audit: commit", "err", err)
		}
	}
}

// bootToken returns a per-boot random module internal token (task/v1 design).
func bootToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(b[:])
}

// remeWorkspaceObjectStore adapts the knowledge S3 store to the ReMe
// workspace syncer's object seam (keeps the two modules decoupled at type
// level; the reme package never imports knowledge).
type remeWorkspaceObjectStore struct {
	store *knowledge.S3Store
}

func (s remeWorkspaceObjectStore) ListObjects(ctx context.Context, prefix string) ([]reme.WorkspaceObject, error) {
	objects, err := s.store.ListObjects(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := make([]reme.WorkspaceObject, 0, len(objects))
	for _, o := range objects {
		out = append(out, reme.WorkspaceObject{Key: o.Key, ETag: o.ETag})
	}
	return out, nil
}

func (s remeWorkspaceObjectStore) GetObject(ctx context.Context, key string) ([]byte, error) {
	return s.store.GetObject(ctx, key)
}

func (s remeWorkspaceObjectStore) PutObject(ctx context.Context, key string, content []byte) error {
	return s.store.PutObject(ctx, key, content)
}

// knowledgeS3FromEnv builds the shared knowledge object store from the
// AGENTTEAMS_SERVICE_KNOWLEDGE_S3_* variables. One store serves the KB agent
// indexer, the memory export worker and the ReMe workspace sync; ok=false
// (with a warning) means the caller's feature stays unwired.
func knowledgeS3FromEnv(lg *slog.Logger, purpose string) (*knowledge.S3Store, string, bool) {
	endpoint := os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ENDPOINT")
	accessKey := os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ACCESS_KEY")
	if endpoint == "" || accessKey == "" {
		lg.Warn(purpose+": knowledge object store not configured", "hint", "set AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ENDPOINT/_ACCESS_KEY")
		return nil, "", false
	}
	bucket := os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_BUCKET")
	if bucket == "" {
		bucket = "agentteams-storage"
	}
	store, err := knowledge.NewS3Store(knowledge.S3Config{
		Endpoint:  endpoint,
		AccessKey: accessKey,
		SecretKey: os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_SECRET_KEY"),
		Bucket:    bucket,
		Region:    os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_S3_REGION"),
	})
	if err != nil {
		lg.Warn(purpose+": knowledge object store not usable", "err", err)
		return nil, "", false
	}
	return store, bucket, true
}

// memoryExportUploader adapts the knowledge S3Store to the memory gateway's
// ObjectUploader and GCObjectStore seams (keeps the two modules decoupled
// at type level; the memory package never imports knowledge).
type memoryExportUploader struct {
	store *knowledge.S3Store
}

func (u memoryExportUploader) Upload(ctx context.Context, key string, content []byte) error {
	return u.store.PutObject(ctx, key, content)
}

func (u memoryExportUploader) ListObjects(ctx context.Context, prefix string) ([]gateway.GCObject, error) {
	objects, err := u.store.ListObjects(ctx, prefix)
	if err != nil {
		return nil, err
	}
	out := make([]gateway.GCObject, 0, len(objects))
	for _, o := range objects {
		out = append(out, gateway.GCObject{Key: o.Key, LastModified: o.LastModified})
	}
	return out, nil
}

func (u memoryExportUploader) DeleteObject(ctx context.Context, key string) error {
	return u.store.DeleteObject(ctx, key)
}

// knowledgeSourceFromEnv selects the Knowledge API projection source.
//
//	AGENTTEAMS_SERVICE_KNOWLEDGE_FIXTURE=<path>     → reference projection JSON
//	AGENTTEAMS_SERVICE_KNOWLEDGE_BACKEND=fixture    → empty reference catalog
//	ops pool available (AGENTTEAMS_SERVICE_OPS_DSN) → DB projection source:
//	    the six routes are served from knowledge_nodes/knowledge_edges, which
//	    the knowledge.Indexer fills from ReMe object storage (agent scopes)
//	    and the PowerContext proxy (human/team/project scopes). Object
//	    storage is configured with:
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ENDPOINT
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_S3_ACCESS_KEY
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_S3_SECRET_KEY
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_S3_BUCKET (default agentteams-storage)
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_S3_REGION  (default us-east-1)
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_STORAGE_PREFIX (default "")
//	    Agent graph authority (optional; absent = existing S3 wikilink
//	    extraction for every agent scope):
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_URL_TEMPLATE
//	            must contain {owner}; may contain {agent_id}
//	            e.g. http://worker-{owner}:8088/api/agents/{agent_id}/memory/graph
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_METHOD (GET default; POST for ReMe HTTP /graph_snapshot)
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_AGENT_ID (default "default")
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_BEARER_TOKEN (optional)
//	        AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_TIMEOUT (default 5s)
//	    The PowerContext probe is enabled when the in-process PowerContext
//	    proxy is mounted (PowerContextProxyEnabled=true) and talks to the
//	    service own /internal/v1/mem artifact routes with the internal
//	    bearer token.
//	otherwise (default)                             → honest 503 "not wired"
//
// The fixture branches keep byte-for-byte current behavior for the
// reference/acceptance harnesses; the DB branch is the production path. The
// default is deliberately the not-wired source: with no ops DSN the routes
// must say so, never serve a fake "successful" empty projection.
func knowledgeSourceFromEnv(lg *slog.Logger, cfg *config.Config, opsPool *sql.DB) knowledge.Source {
	if fixture := os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_FIXTURE"); fixture != "" {
		source := knowledge.NewMemorySource()
		if err := source.LoadFile(fixture); err != nil {
			lg.Warn("knowledge fixture not loaded; keeping the routes in not-wired mode", "path", fixture, "err", err)
			return knowledge.NewUnwiredSource("knowledge fixture failed to load")
		}
		lg.Info("knowledge reference projection loaded from fixture", "path", fixture)
		return source
	}
	if os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_BACKEND") == "fixture" {
		return knowledge.NewMemorySource()
	}
	if opsPool != nil {
		return knowledgeDBSourceFromEnv(lg, cfg, opsPool)
	}
	lg.Warn("knowledge backend unwired; the six routes answer 503 (no ops DSN)")
	return knowledge.NewUnwiredSource("")
}

// knowledgeDBSourceFromEnv assembles the DB projection source over the ops
// pool plus its two backing-store seams (ReMe object storage, PowerContext
// probe). A seam that is not configured simply leaves the corresponding
// scopes empty (honestly); the routes themselves never 503 on the read path
// because of a missing seam — only Reindex does (ErrBackendNotWired).
func knowledgeDBSourceFromEnv(lg *slog.Logger, cfg *config.Config, opsPool *sql.DB) knowledge.Source {
	ix := &knowledge.Indexer{
		DB:            opsPool,
		StoragePrefix: os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_STORAGE_PREFIX"),
		Log:           lg,
	}
	if store, bucket, ok := knowledgeS3FromEnv(lg, "knowledge agent scopes"); ok {
		ix.Objects = store
		ix.Bucket = bucket
	}
	if template := strings.TrimSpace(os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_URL_TEMPLATE")); template != "" {
		timeout := 5 * time.Second
		if raw := strings.TrimSpace(os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_TIMEOUT")); raw != "" {
			parsed, err := time.ParseDuration(raw)
			if err != nil || parsed <= 0 {
				lg.Warn("invalid knowledge reme graph timeout; using default 5s", "value", raw)
			} else {
				timeout = parsed
			}
		}
		graphClient, err := knowledge.NewHTTPGraphSnapshotClient(knowledge.HTTPGraphSnapshotConfig{
			URLTemplate: template,
			Method:      os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_METHOD"),
			AgentID:     os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_AGENT_ID"),
			BearerToken: os.Getenv("AGENTTEAMS_SERVICE_KNOWLEDGE_REME_GRAPH_BEARER_TOKEN"),
			Timeout:     timeout,
		})
		if err != nil {
			lg.Warn("knowledge reme graph snapshot client not usable; agent graph falls back to S3 wikilinks", "err", err)
		} else {
			ix.Graph = graphClient
			lg.Info("knowledge reme graph snapshot enabled for agent scopes")
		}
	}
	if cfg != nil && cfg.PowerContextProxyEnabled && cfg.InternalToken != "" {
		base, err := gateway.LoopbackBaseURL(cfg.ListenAddr, "/internal/v1/mem")
		if err != nil {
			lg.Warn("powercontext probe not enabled for the knowledge indexer", "err", err)
		} else {
			ix.PC = knowledge.NewHTTPPCProbe(base, cfg.InternalToken)
		}
	}
	lg.Info("knowledge DB projection source enabled", "object_storage", ix.Objects != nil, "pc_probe", ix.PC != nil, "reme_graph", ix.Graph != nil)
	return knowledge.NewDBSource(opsPool, ix, lg.With("component", "knowledge"))
}

// effectiveMFGraphOpsDSN returns the module's outbox-write connection: the
// dedicated MFGRAPH_OPS_DSN when configured, else the service ops DSN (whose
// account then needs INSERT on ops.module_outbox, memo §2.4).
func effectiveMFGraphOpsDSN(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	if cfg.MFGraphOpsDSN != "" {
		return cfg.MFGraphOpsDSN
	}
	return cfg.OpsDSN
}

// moduleProxyLimits builds the kernel->module reverse-proxy limits from the
// existing AGENTTEAMS_MODULE_PROXY_* variables . Zero limits keep the
// historical defaults: 8 MiB body, the process-wide HTTP server timeouts, and
// no process-wide body-cap exemption. Upload routes opt in explicitly:
//
//	AGENTTEAMS_MODULE_PROXY_MAX_BODY            module-wide body cap
//	AGENTTEAMS_MODULE_PROXY_TIMEOUT             module-wide request timeout
//	AGENTTEAMS_MODULE_PROXY_ROUTE_MAX_BODY      prefix=bytes,... route body caps
//	AGENTTEAMS_MODULE_PROXY_ROUTE_TIMEOUT       prefix=duration,... route timeouts
//
// A route body cap also exempts exactly that route from the HTTP face's 1 MiB
// process guard (the proxy's cap is the authority); nothing else changes.
func moduleProxyLimits() supervisor.ProxyLimits {
	limits := supervisor.ProxyLimits{}
	if v := os.Getenv("AGENTTEAMS_MODULE_PROXY_MAX_BODY"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			limits.MaxBody = n
		}
	}
	if v := os.Getenv("AGENTTEAMS_MODULE_PROXY_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			limits.Timeout = d
		}
	}
	if v := os.Getenv("AGENTTEAMS_MODULE_PROXY_ROUTE_MAX_BODY"); v != "" {
		limits.RouteMaxBody = map[string]int64{}
		for _, pair := range strings.Split(v, ",") {
			kv := strings.SplitN(strings.TrimSpace(pair), "=", 2)
			if len(kv) != 2 {
				continue
			}
			n, err := strconv.ParseInt(kv[1], 10, 64)
			if err == nil && n > 0 && strings.HasPrefix(kv[0], "/") {
				limits.RouteMaxBody[kv[0]] = n
			}
		}
	}
	if v := os.Getenv("AGENTTEAMS_MODULE_PROXY_ROUTE_TIMEOUT"); v != "" {
		limits.RouteTimeout = map[string]time.Duration{}
		for _, pair := range strings.Split(v, ",") {
			kv := strings.SplitN(strings.TrimSpace(pair), "=", 2)
			if len(kv) != 2 {
				continue
			}
			d, err := time.ParseDuration(kv[1])
			if err == nil && d > 0 && strings.HasPrefix(kv[0], "/") {
				limits.RouteTimeout[kv[0]] = d
			}
		}
	}
	return limits
}

// applyMFGraphProxyDefaults gives the MFGraph object/upload routes their
// documented 1 GiB/600s proxy budget when the operator has not configured an
// explicit override. The process-wide 1 MiB guard remains in force for every
// other route. Explicit AGENTTEAMS_MODULE_PROXY_ROUTE_* entries win per prefix.
func applyMFGraphProxyDefaults(limits *supervisor.ProxyLimits) {
	if limits == nil {
		return
	}
	if limits.RouteMaxBody == nil {
		limits.RouteMaxBody = map[string]int64{}
	}
	if limits.RouteTimeout == nil {
		limits.RouteTimeout = map[string]time.Duration{}
	}
	const body = int64(1 << 30)
	const timeout = 600 * time.Second
	for _, prefix := range []string{"/internal/v1/mfgraph/objects/", "/internal/v1/mfgraph/uploads/"} {
		if _, ok := limits.RouteMaxBody[prefix]; !ok {
			limits.RouteMaxBody[prefix] = body
		}
		if _, ok := limits.RouteTimeout[prefix]; !ok {
			limits.RouteTimeout[prefix] = timeout
		}
	}
}

// moduleProxyBodyExempt reports whether path belongs to a mounted module proxy
// and carries an operator-configured body cap, so the HTTP face must let the
// proxy enforce that cap instead of pre-empting the request with the
// process-wide 1 MiB guard. Every other path (and every module proxy route
// without an explicit cap) keeps the default guard.
func moduleProxyBodyExempt(limits supervisor.ProxyLimits, mounts []string, path string) bool {
	if !limits.ExplicitBodyLimit(path) {
		return false
	}
	for _, prefix := range mounts {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// resourceImportBodyExempt is the route-specific body-cap override for the
// controller's resource projection import. The handler enforces the actual
// 4 MiB batch limit itself; this only lets the request past the kernel's
// general 1 MiB guard.
func resourceImportBodyExempt(path string) bool {
	return path == resources.ProjectionImportPath
}

// mountMFGraphInternal mounts the supervised MFGraph proxy on the internal
// mux . Callers must wrap the mux with the bearer + verified-claims guard:
// the proxy only forwards requests whose claims the controller gateway signed.
// The supervisor strips every client-supplied identity/token header; inject
// then adds the kernel-verified claims and the module's internal token.
func mountMFGraphInternal(mux *http.ServeMux, rt *mfgraph.Runtime, limits supervisor.ProxyLimits) {
	token := rt.Token()
	inject := func(out *http.Request) {
		task.InjectVerifiedHeaders(out)
		out.Header.Set("X-Atf-Internal-Token", token)
	}
	mux.Handle("/internal/v1/mfgraph/", rt.Supervisor().ProxyWithLimits(mfgraph.ModuleID, inject, limits))
}
