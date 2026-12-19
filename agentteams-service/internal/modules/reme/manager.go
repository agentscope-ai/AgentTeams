package reme

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Config is the deployment configuration for the per-agent ReMe manager.
type Config struct {
	// VenvBin is the ReMe CLI inside the manager venv
	// (e.g. /opt/reme-venv/bin/reme). Required to start any agent.
	VenvBin string
	// WorkspaceRoot is the on-volume root for agent workspaces
	// (e.g. /data/reme). Each agent gets WorkspaceRoot/<agentID>/.
	WorkspaceRoot string
	// BasePort is the first container-internal 127.0.0.1 port handed out
	// (agents use BasePort..BasePort+MaxAgents-1).
	BasePort int
	// MaxAgents caps simultaneously provisioned agents (port pool).
	MaxAgents int
	// IdleSeconds is the idle-reclaim threshold on last_active_at.
	IdleSeconds int
	// ReadyTimeout bounds the post-spawn health wait.
	ReadyTimeout time.Duration
	// MaxRestarts bounds automatic crash restarts per agent process.
	MaxRestarts int
}

func (c *Config) withDefaults() {
	if c.BasePort <= 0 {
		c.BasePort = 24000
	}
	if c.MaxAgents <= 0 {
		c.MaxAgents = 16
	}
	if c.IdleSeconds <= 0 {
		c.IdleSeconds = 1800
	}
	if c.ReadyTimeout <= 0 {
		c.ReadyTimeout = 30 * time.Second
	}
	if c.MaxRestarts < 0 {
		c.MaxRestarts = 3
	}
}

// Manager owns the per-agent ReMe process lifecycle and the durable config
// rows. Process state is in-memory; the store row is the durable source of
// "which agents exist and how to reach them".
// WorkspaceHydrator restores an empty agent workspace from durable storage
// before its ReMe process starts (implemented by WorkspaceSyncer.Hydrate).
type WorkspaceHydrator interface {
	Hydrate(ctx context.Context, cfg *AgentConfig) (int, error)
}

type Manager struct {
	store Store
	cfg   Config
	log   *slog.Logger
	// Hydrator, when set, restores an empty workspace before the process
	// spawns (doc 10 §7 pull). Nil = start with whatever is on disk.
	Hydrator WorkspaceHydrator

	mu    sync.Mutex
	procs map[string]*proc
	// activateLocks serialise Activate per agent: concurrent on-demand starts
	// (the proxy's lazy start after idle reclaim) spawn that agent once, and
	// activating one agent never blocks another agent's activation.
	activateLocks sync.Map // agentID -> *sync.Mutex
}

// ErrAtCapacity is returned by Activate when REME_MAX_AGENTS agents are
// already running; the route layer answers 503 (design doc 10 §6).
var ErrAtCapacity = errors.New("reme: agent capacity reached")

// activateLock returns the per-agent activation mutex, creating it on first
// use (entries stay for the life of the process; bounded by the agent count).
func (m *Manager) activateLock(agentID string) *sync.Mutex {
	lock, _ := m.activateLocks.LoadOrStore(agentID, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

type proc struct {
	cfg        *AgentConfig
	cmd        *exec.Cmd
	restarts   int
	state      string        // running | stopped | degraded
	done       chan struct{} // closed when the current process exits
	stopping   bool
	lastActive time.Time
	activeNote time.Time // last DB write of last_active_at (throttle)
}

// NewManager builds a manager over the given store. store may be nil only in
// tests that never touch the database.
func NewManager(store Store, cfg Config, log *slog.Logger) *Manager {
	cfg.withDefaults()
	if log == nil {
		log = slog.Default()
	}
	return &Manager{store: store, cfg: cfg, log: log, procs: map[string]*proc{}}
}

var agentIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// SanitizeAgentID validates an agent identifier so it is safe as a workspace
// directory name and a proxy path segment.
func SanitizeAgentID(id string) (string, error) {
	if !agentIDRe.MatchString(id) {
		return "", fmt.Errorf("reme: invalid agent id %q (must match %s)", id, agentIDRe.String())
	}
	return id, nil
}

// token is one 128-bit random hex string (64 chars) for REME_API_TOKEN.
func newToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("reme: token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// Provision creates (or returns the existing) reme_agent_config row for an
// agent. It allocates the lowest free port in the pool and generates the
// per-agent token. Idempotent: an existing row is returned untouched.
func (m *Manager) Provision(ctx context.Context, agentID string) (*AgentConfig, error) {
	id, err := SanitizeAgentID(agentID)
	if err != nil {
		return nil, err
	}
	if m.store != nil {
		if cfg, err := m.store.Get(ctx, id); err == nil {
			return cfg, nil
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	port, err := m.allocatePort(ctx)
	if err != nil {
		return nil, err
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	cfg := &AgentConfig{
		AgentID:      id,
		WorkspaceDir: filepath.Join(m.cfg.WorkspaceRoot, id),
		Endpoint:     fmt.Sprintf("/internal/v1/reme/%s", id),
		ReMePort:     port,
		APIToken:     token,
		Status:       StatusProvisioned,
	}
	if m.store != nil {
		if err := m.store.Put(ctx, cfg); err != nil {
			return nil, err
		}
	}
	m.log.Info("reme agent provisioned", "agent", id, "port", port)
	return cfg, nil
}

// allocatePort returns the lowest unused port in [BasePort, BasePort+MaxAgents).
// Durable rows (store) are the source; the in-memory map is a safety net for
// ports handed out but not yet persisted.
func (m *Manager) allocatePort(ctx context.Context) (int, error) {
	used := map[int]bool{}
	if m.store != nil {
		rows, err := m.store.List(ctx)
		if err != nil {
			return 0, err
		}
		for _, r := range rows {
			used[r.ReMePort] = true
		}
	}
	m.mu.Lock()
	for _, p := range m.procs { // in-memory safety net
		used[p.cfg.ReMePort] = true
	}
	for port := m.cfg.BasePort; port < m.cfg.BasePort+m.cfg.MaxAgents; port++ {
		if !used[port] {
			m.mu.Unlock()
			return port, nil
		}
	}
	m.mu.Unlock()
	return 0, fmt.Errorf("reme: no free ports in pool %d..%d", m.cfg.BasePort, m.cfg.BasePort+m.cfg.MaxAgents-1)
}

// Activate starts the agent's ReMe process (idempotent while running). The
// store row must exist (Provision first). Concurrent activations of the same
// agent are serialised; the row read is done outside the process-map lock so
// a slow database never blocks other agents' state queries.
func (m *Manager) Activate(ctx context.Context, agentID string) error {
	lock := m.activateLock(agentID)
	lock.Lock()
	defer lock.Unlock()

	m.mu.Lock()
	p, ok := m.procs[agentID]
	running := ok && p.state == "running" && p.cmd != nil && p.cmd.Process != nil
	m.mu.Unlock()
	if running {
		return nil // already running
	}
	if m.store == nil {
		return errors.New("reme: store not configured")
	}
	cfg, err := m.store.Get(ctx, agentID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("reme: %s not provisioned; call Provision first", agentID)
		}
		return err
	}
	// The port pool bounds provisioned agents; a lowered REME_MAX_AGENTS can
	// still leave more running than allowed, so enforce the cap here too
	// (design doc 10 §6: fail closed instead of overcommitting).
	if n := m.CountRunning(); n >= m.cfg.MaxAgents {
		return fmt.Errorf("%w (%d/%d running)", ErrAtCapacity, n, m.cfg.MaxAgents)
	}
	// Hydrate an empty workspace from the object store before the process can
	// read it (doc 10 §7 pull). A hydration failure aborts the activation; the
	// row stays as it was so a later request retries.
	if m.Hydrator != nil {
		n, err := m.Hydrator.Hydrate(ctx, cfg)
		if err != nil {
			return fmt.Errorf("reme: hydrate %s: %w", agentID, err)
		}
		if n > 0 {
			m.log.Info("reme workspace hydrated", "agent", agentID, "objects", n)
		}
	}
	// "starting" until the readiness probe passes: a concurrent request must
	// not treat a half-started process as usable, and CountRunning only
	// counts ready processes.
	m.mu.Lock()
	p = &proc{cfg: cfg, state: "starting"}
	m.procs[agentID] = p
	m.mu.Unlock()

	if err := m.spawn(ctx, p); err != nil {
		m.mu.Lock()
		p.state = "degraded"
		delete(m.procs, agentID)
		m.mu.Unlock()
		m.setStoreStatus(ctx, agentID, StatusDegraded, cfg.Version)
		return err
	}
	if m.store != nil {
		// Mark running; CAS on the version read above. A concurrent writer
		// (another Activate) is harmless: the row is already running.
		if _, err := m.store.SetStatus(ctx, agentID, StatusRunning, cfg.Version); err != nil && !errors.Is(err, ErrCAS) {
			m.log.Warn("reme: status update failed", "agent", agentID, "error", err)
		}
	}
	m.log.Info("reme agent activated", "agent", agentID, "port", cfg.ReMePort, "pid", p.cmd.Process.Pid)
	// An activation counts as activity: without this a re-activated agent
	// whose durable last_active_at is still the old request time would be
	// reclaimed again on the very next idle sweep.
	m.TouchActive(agentID)
	return nil
}

func (m *Manager) spawn(ctx context.Context, p *proc) error {
	if err := os.MkdirAll(p.cfg.WorkspaceDir, 0o700); err != nil {
		return fmt.Errorf("reme: workspace dir: %w", err)
	}
	if m.cfg.VenvBin == "" {
		return errors.New("reme: VenvBin not configured (AGENTTEAMS_SERVICE_REME_VENV)")
	}
	args := []string{
		"start",
		"workspace_dir=" + p.cfg.WorkspaceDir,
		"daily_dir=memory", // KB agent indexer reads memory/ + digest/ segments
		"digest_dir=digest",
		"service.port=" + strconv.Itoa(p.cfg.ReMePort),
		"enable_logo=false",
	}
	cmd := exec.Command(m.cfg.VenvBin, args...)
	cmd.Env = append(os.Environ(),
		"REME_API_TOKEN="+p.cfg.APIToken,
		"APP_NAME=ReMe-"+p.cfg.AgentID,
	)
	cmd.Dir = p.cfg.WorkspaceDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, _ := os.CreateTemp("", "reme-"+p.cfg.AgentID+"-out-*.log")
	stderr, _ := os.CreateTemp("", "reme-"+p.cfg.AgentID+"-err-*.log")
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("reme: start %s: %w", p.cfg.AgentID, err)
	}
	m.mu.Lock()
	p.cmd = cmd
	p.done = make(chan struct{})
	m.mu.Unlock()

	// Wait for the HTTP face to answer on the loopback port. ReMe main
	// (0.4.3 @ 0f2f673) exposes no /version route; readiness is the same
	// signal upstream's own find_reme uses: a 2xx on /openapi.json with the
	// instance token, or a 401 carrying the "ReMe realm=\"ReMe\""
	// challenge (proof a token-protected ReMe is listening).
	deadline := time.Now().Add(m.cfg.ReadyTimeout)
	ready := false
	for time.Now().Before(deadline) {
		if m.probe(p.cfg.ReMePort, p.cfg.APIToken) {
			ready = true
			break
		}
		select {
		case <-ctx.Done():
			m.kill(p)
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	if !ready {
		m.kill(p)
		return fmt.Errorf("reme: %s not ready within %s (port %d)", p.cfg.AgentID, m.cfg.ReadyTimeout, p.cfg.ReMePort)
	}
	m.mu.Lock()
	p.state = "running"
	done := p.done
	m.mu.Unlock()
	go m.monitor(p, cmd, done)
	return nil
}

// monitor restarts the process on unexpected exit (bounded) or marks it
// degraded after the restart budget is exhausted. cmd/done belong to one
// spawn generation; after a restart the stale monitor returns without
// touching the new generation (supervisor semantics).
func (m *Manager) monitor(p *proc, cmd *exec.Cmd, done chan struct{}) {
	err := cmd.Wait()
	close(done)
	m.mu.Lock()
	if p.stopping {
		m.mu.Unlock()
		return
	}
	if p.cmd != cmd {
		// A newer generation owns the slot; this monitor is stale.
		m.mu.Unlock()
		return
	}
	p.restarts++
	attempt := p.restarts
	m.mu.Unlock()
	if err != nil {
		m.log.Warn("reme agent process exited", "agent", p.cfg.AgentID, "error", err, "attempt", attempt)
	}
	if attempt > m.cfg.MaxRestarts {
		m.mu.Lock()
		p.state = "degraded"
		m.mu.Unlock()
		if m.store != nil {
			if cfg, gerr := m.store.Get(context.Background(), p.cfg.AgentID); gerr == nil {
				m.setStoreStatus(context.Background(), p.cfg.AgentID, StatusDegraded, cfg.Version)
			}
		}
		return
	}
	// Bounded backoff restart.
	backoff := time.Duration(attempt) * 2 * time.Second
	time.Sleep(backoff)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	m.mu.Lock()
	// Re-read durable config so a token rotation is picked up.
	if m.store != nil {
		if cfg, gerr := m.store.Get(ctx, p.cfg.AgentID); gerr == nil {
			p.cfg = cfg
		}
	}
	m.mu.Unlock()
	if err := m.spawn(ctx, p); err != nil {
		m.log.Error("reme agent restart failed", "agent", p.cfg.AgentID, "error", err)
	}
}

// Reclaim stops the agent's process gracefully and records status=reclaimed.
// The workspace directory and config row are kept (re-Activate restores).
func (m *Manager) Reclaim(ctx context.Context, agentID string) error {
	m.mu.Lock()
	p, ok := m.procs[agentID]
	m.mu.Unlock()
	if !ok {
		// Not running in this process: just persist the transition if the row
		// says running.
		if m.store != nil {
			cfg, err := m.store.Get(ctx, agentID)
			if errors.Is(err, ErrNotFound) {
				return ErrNotFound
			} else if err != nil {
				return err
			}
			if cfg.Status == StatusRunning {
				if _, err := m.store.SetStatus(ctx, agentID, StatusReclaimed, cfg.Version); err != nil {
					return err
				}
			}
		}
		return nil
	}
	m.mu.Lock()
	p.stopping = true
	m.mu.Unlock()
	m.stopProcess(p)
	m.mu.Lock()
	delete(m.procs, agentID)
	m.mu.Unlock()
	if m.store != nil {
		cfg, err := m.store.Get(ctx, agentID)
		if err == nil {
			if _, err := m.store.SetStatus(ctx, agentID, StatusReclaimed, cfg.Version); err != nil && !errors.Is(err, ErrCAS) {
				m.log.Warn("reme: reclaim status update failed", "agent", agentID, "error", err)
			}
		}
	}
	m.log.Info("reme agent reclaimed", "agent", agentID)
	return nil
}

// stopProcess terminates the process group (SIGTERM, then SIGKILL).
func (m *Manager) stopProcess(p *proc) {
	if p.cmd == nil || p.cmd.Process == nil {
		return
	}
	pid := p.cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-p.done:
		return
	case <-time.After(10 * time.Second):
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func (m *Manager) kill(p *proc) {
	m.stopProcess(p)
}

// Recover re-spawns agents whose durable row says running (service restart:
// processes are not durable, rows are). Called once at service startup.
func (m *Manager) Recover(ctx context.Context) {
	if m.store == nil {
		return
	}
	rows, err := m.store.List(ctx)
	if err != nil {
		m.log.Warn("reme: recover list failed", "error", err)
		return
	}
	for _, cfg := range rows {
		if cfg.Status != StatusRunning {
			continue
		}
		m.mu.Lock()
		if _, ok := m.procs[cfg.AgentID]; ok {
			m.mu.Unlock()
			continue
		}
		m.mu.Unlock()
		m.log.Info("reme: recovering agent from durable state", "agent", cfg.AgentID)
		if err := m.Activate(ctx, cfg.AgentID); err != nil {
			m.log.Error("reme: recovery failed", "agent", cfg.AgentID, "error", err)
		}
	}
}

// ReclaimIdle stops running agents idle longer than IdleSeconds.
// Returns the reclaimed agent ids (empty when none qualified).
func (m *Manager) ReclaimIdle(ctx context.Context) []string {
	var reclaimed []string
	rows, err := m.store.List(ctx)
	if err != nil || m.store == nil {
		return nil
	}
	threshold := time.Duration(m.cfg.IdleSeconds) * time.Second
	for _, cfg := range rows {
		if cfg.Status != StatusRunning || cfg.LastActiveAt == nil {
			continue
		}
		if time.Since(*cfg.LastActiveAt) < threshold {
			continue
		}
		m.mu.Lock()
		_, running := m.procs[cfg.AgentID]
		m.mu.Unlock()
		if !running {
			continue
		}
		m.log.Info("reme: idle reclaim", "agent", cfg.AgentID, "idle", time.Since(*cfg.LastActiveAt).Round(time.Second))
		if err := m.Reclaim(ctx, cfg.AgentID); err != nil {
			m.log.Warn("reme: idle reclaim failed", "agent", cfg.AgentID, "error", err)
			continue
		}
		reclaimed = append(reclaimed, cfg.AgentID)
	}
	return reclaimed
}

// CountRunning returns the number of agents with a live supervised process.
func (m *Manager) CountRunning() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, p := range m.procs {
		if p.state == "running" && p.cmd != nil && p.cmd.Process != nil {
			n++
		}
	}
	return n
}

// GetProcessState returns the in-memory state for status listings.
func (m *Manager) GetProcessState(agentID string) (state string, pid int, restarts int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.procs[agentID]
	if !ok {
		return "absent", 0, 0
	}
	pid = 0
	if p.cmd != nil && p.cmd.Process != nil {
		pid = p.cmd.Process.Pid
	}
	return p.state, pid, p.restarts
}

// probe checks whether the agent's ReMe HTTP face is up on its loopback
// port, mirroring upstream find_reme's identification logic (ReMe main has
// no /version route): a 2xx on /openapi.json with the instance token, or a
// 401 carrying the ReMe challenge header (the token-protected instance
// answers before routing). Anything else (connection refused, a foreign
// listener's response) keeps probing until the ready timeout.
func (m *Manager) probe(port int, token string) bool {
	client := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/openapi.json", port), nil)
	if err != nil {
		return false
	}
	if token != "" {
		req.Header.Set("X-ReMe-API-Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true
	}
	return resp.StatusCode == http.StatusUnauthorized &&
		strings.Contains(challenge, `ReMe realm="ReMe"`)
}

// setStoreStatus best-effort CAS update used on failure paths (logs only).
func (m *Manager) setStoreStatus(ctx context.Context, agentID, status string, version int64) {
	if _, err := m.store.SetStatus(ctx, agentID, status, version); err != nil && !errors.Is(err, ErrCAS) {
		m.log.Warn("reme: status update failed", "agent", agentID, "status", status, "error", err)
	}
}

// TouchActive is called by the proxy on every forwarded request. It updates
// the in-memory timestamp immediately and writes the durable row at most
// every 30s (throttled; the reclaim threshold is minutes-scale).
func (m *Manager) TouchActive(agentID string) {
	now := time.Now().UTC()
	shouldWrite := false
	m.mu.Lock()
	if p, ok := m.procs[agentID]; ok {
		p.lastActive = now
		shouldWrite = now.Sub(p.activeNote) >= 30*time.Second || p.activeNote.IsZero()
		if shouldWrite {
			p.activeNote = now
		}
	}
	m.mu.Unlock()
	if shouldWrite && m.store != nil {
		// Best effort; failures only affect reclaim precision, never the
		// forwarded request.
		go func(id string, at time.Time) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := m.store.MarkActive(ctx, id, at); err != nil {
				m.log.Warn("reme: mark active failed", "agent", id, "error", err)
			}
		}(agentID, now)
	}
}
