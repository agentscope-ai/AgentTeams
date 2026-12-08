// Package supervisor owns module child processes: spawn, UDS-only HTTP
// protocol, health/ready probes, crash restart with backoff, graceful stop,
// and the kernel-side reverse proxy that injects the verified identity
// headers and strips any client-supplied identity.
package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// State is the supervised module state.
type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateHealthy  State = "healthy"
	StateDegraded State = "degraded"
	StateStopping State = "stopping"
	StateFailed   State = "failed"
)

// Spec is one module process contract (55 §7 / 29 §2).
type Spec struct {
	ID           string
	Version      string
	SocketPath   string
	Command      []string
	Env          []string // DB DSNs, module id, log config; never logged
	Dir          string
	HealthPath   string
	ReadyPath    string
	ReadyTimeout time.Duration
	StopTimeout  time.Duration
	MaxRestarts  int
	BackoffBase  time.Duration
	BackoffCap   time.Duration
}

// Status is one module's observable state.
type Status struct {
	ID        string    `json:"id"`
	Version   string    `json:"version"`
	State     State     `json:"state"`
	PID       int       `json:"pid,omitempty"`
	Socket    string    `json:"socket"`
	Restarts  int       `json:"restarts"`
	LastError string    `json:"last_error,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
}

type managed struct {
	spec      Spec
	state     State
	cmd       *exec.Cmd
	restarts  int
	lastError string
	startedAt time.Time
	stopping  bool
	done      chan struct{} // closed when the current process exits
}

// Supervisor manages the module processes of one kernel instance.
type Supervisor struct {
	Log *slog.Logger

	mu   sync.Mutex
	mods map[string]*managed
}

// New returns an empty supervisor.
func New(log *slog.Logger) *Supervisor {
	return &Supervisor{Log: log, mods: map[string]*managed{}}
}

func (s *Supervisor) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func withDefaults(spec *Spec) {
	if spec.HealthPath == "" {
		spec.HealthPath = "/healthz"
	}
	if spec.ReadyPath == "" {
		spec.ReadyPath = "/readyz"
	}
	if spec.ReadyTimeout <= 0 {
		spec.ReadyTimeout = 30 * time.Second
	}
	if spec.StopTimeout <= 0 {
		spec.StopTimeout = 10 * time.Second
	}
	if spec.MaxRestarts < 0 {
		spec.MaxRestarts = 0
	}
	if spec.BackoffBase <= 0 {
		spec.BackoffBase = time.Second
	}
	if spec.BackoffCap <= 0 {
		spec.BackoffCap = 30 * time.Second
	}
}

// Start spawns the module, waits for /healthz + /readyz, and records it as
// healthy. A crash after that is restarted in the background (bounded).
func (s *Supervisor) Start(ctx context.Context, spec Spec) error {
	if spec.ID == "" || spec.SocketPath == "" || len(spec.Command) == 0 {
		return errors.New("supervisor: id, socket and command are required")
	}
	withDefaults(&spec)
	if err := os.MkdirAll(filepath.Dir(spec.SocketPath), 0o700); err != nil {
		return fmt.Errorf("supervisor: socket dir: %w", err)
	}
	_ = os.Remove(spec.SocketPath)
	s.mu.Lock()
	if _, exists := s.mods[spec.ID]; exists {
		s.mu.Unlock()
		return fmt.Errorf("supervisor: module %s already managed", spec.ID)
	}
	m := &managed{spec: spec, state: StateStarting}
	s.mods[spec.ID] = m
	s.mu.Unlock()
	if err := s.spawn(ctx, m); err != nil {
		s.setFailed(m, err)
		return err
	}
	return nil
}

// Restart stops the managed process (if running) and spawns it again with
// the stored spec, resetting the manual-restart error state. Used by the
// kernel health-to-process gate after a module activation.
func (s *Supervisor) Restart(ctx context.Context, id string) error {
	s.mu.Lock()
	m, ok := s.mods[id]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("supervisor: module %s is not managed", id)
	}
	if m.state == StateStopping {
		s.mu.Unlock()
		return fmt.Errorf("supervisor: module %s is stopping", id)
	}
	m.stopping = false
	m.state = StateStarting
	m.lastError = ""
	s.mu.Unlock()
	if err := s.Stop(id); err != nil {
		return err
	}
	s.mu.Lock()
	m.stopping = false
	m.state = StateStarting
	s.mu.Unlock()
	if err := s.spawn(ctx, m); err != nil {
		s.setFailed(m, err)
		return err
	}
	return nil
}

// RestartWithSpec replaces the stored spec (for example the directory of a
// freshly activated module version) and restarts the process on it, starting
// the module when it is not managed yet. Used by the kernel health-to-process
// gate after an activation.
func (s *Supervisor) RestartWithSpec(ctx context.Context, spec Spec) error {
	if spec.ID == "" || spec.SocketPath == "" || len(spec.Command) == 0 {
		return errors.New("supervisor: id, socket and command are required")
	}
	withDefaults(&spec)
	s.mu.Lock()
	if _, ok := s.mods[spec.ID]; !ok {
		s.mu.Unlock()
		return s.Start(ctx, spec)
	}
	s.mods[spec.ID].spec = spec
	s.mu.Unlock()
	return s.Restart(ctx, spec.ID)
}

// Has reports whether a module id is managed by this supervisor.
func (s *Supervisor) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.mods[id]
	return ok
}

func (s *Supervisor) setFailed(m *managed, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m.state = StateFailed
	m.lastError = err.Error()
}

func (s *Supervisor) spawn(ctx context.Context, m *managed) error {
	s.mu.Lock()
	if m.stopping {
		s.mu.Unlock()
		return errors.New("supervisor: module is stopping")
	}
	m.state = StateStarting
	cmd := exec.Command(m.spec.Command[0], m.spec.Command[1:]...)
	if m.spec.Dir != "" {
		cmd.Dir = m.spec.Dir
	}
	cmd.Env = append(os.Environ(), m.spec.Env...)
	cmd.Stdout = &logWriter{log: s.log(), id: m.spec.ID, stream: "stdout"}
	cmd.Stderr = &logWriter{log: s.log(), id: m.spec.ID, stream: "stderr"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("supervisor: start %s: %w", m.spec.ID, err)
	}
	m.cmd = cmd
	m.done = make(chan struct{})
	done := m.done
	s.mu.Unlock()
	go s.monitor(m, cmd, done)
	if err := s.waitReady(ctx, m); err != nil {
		_ = s.terminate(m, false)
		return err
	}
	s.mu.Lock()
	if m.state != StateFailed && m.state != StateStopping {
		m.state = StateHealthy
		m.startedAt = time.Now().UTC()
	}
	s.mu.Unlock()
	return nil
}

func (s *Supervisor) monitor(m *managed, cmd *exec.Cmd, done chan struct{}) {
	err := cmd.Wait()
	close(done)
	s.mu.Lock()
	if m.stopping {
		m.state = StateStopped
		s.mu.Unlock()
		return
	}
	if m.cmd != cmd {
		s.mu.Unlock()
		return
	}
	m.restarts++
	m.state = StateDegraded
	if err != nil {
		m.lastError = err.Error()
	}
	attempt := m.restarts
	max := m.spec.MaxRestarts
	backoff := m.spec.BackoffBase << uint(attempt-1)
	if backoff > m.spec.BackoffCap {
		backoff = m.spec.BackoffCap
	}
	if max > 0 && attempt > max {
		m.state = StateFailed
		m.lastError = fmt.Sprintf("crash loop: %d restarts (%s)", attempt-1, m.lastError)
		s.mu.Unlock()
		s.log().Error("module failed after restart limit", "module", m.spec.ID, "restarts", attempt-1)
		return
	}
	s.mu.Unlock()
	s.log().Warn("module exited; restarting", "module", m.spec.ID, "attempt", attempt, "backoff", backoff)
	time.Sleep(backoff)
	s.mu.Lock()
	m.cmd = nil
	s.mu.Unlock()
	if ctx := context.Background(); ctx != nil {
		_ = s.spawn(context.Background(), m)
	}
}

func (s *Supervisor) waitReady(ctx context.Context, m *managed) error {
	deadline := time.Now().Add(m.spec.ReadyTimeout)
	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("supervisor: %s not ready within %s", m.spec.ID, m.spec.ReadyTimeout)
		}
		if err := probe(ctx, m.spec.SocketPath, m.spec.ReadyPath, 2*time.Second); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func probe(ctx context.Context, socket, path string, timeout time.Duration) error {
	if path == "" {
		return nil
	}
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: timeout}
		return d.DialContext(ctx, "unix", socket)
	}}, Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://module"+path, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("supervisor: %s returned HTTP %d", path, resp.StatusCode)
	}
	return nil
}

// Stop sends SIGTERM, waits StopTimeout, then SIGKILL.
func (s *Supervisor) Stop(id string) error {
	s.mu.Lock()
	m, ok := s.mods[id]
	if !ok {
		s.mu.Unlock()
		return nil
	}
	m.stopping = true
	m.state = StateStopping
	cmd := m.cmd
	done := m.done
	s.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if done != nil {
			select {
			case <-done:
			case <-time.After(m.spec.StopTimeout):
				_ = cmd.Process.Kill()
				<-done
			}
		}
	}
	_ = os.Remove(m.spec.SocketPath)
	s.mu.Lock()
	m.state = StateStopped
	m.cmd = nil
	s.mu.Unlock()
	return nil
}

func (s *Supervisor) terminate(m *managed, final bool) error {
	s.mu.Lock()
	// m.stopping is read by monitor() under s.mu; set it in the same
	// critical section as the cmd/done snapshot to avoid a data race
	// (caught by -race on darwin/arm64 with TestSupervisorReadyFailure).
	m.stopping = true
	cmd := m.cmd
	done := m.done
	s.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if done != nil {
		select {
		case <-done:
		case <-time.After(m.spec.StopTimeout):
			_ = cmd.Process.Kill()
			<-done
		}
	}
	if final {
		s.mu.Lock()
		m.state = StateFailed
		s.mu.Unlock()
	}
	return nil
}

// Status returns one module status.
func (s *Supervisor) Status(id string) (Status, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.mods[id]
	if !ok {
		return Status{}, false
	}
	st := Status{ID: m.spec.ID, Version: m.spec.Version, State: m.state, Socket: m.spec.SocketPath, Restarts: m.restarts, LastError: m.lastError, StartedAt: m.startedAt}
	if m.cmd != nil && m.cmd.Process != nil {
		st.PID = m.cmd.Process.Pid
	}
	return st, true
}

// StatusAll returns every module status.
func (s *Supervisor) StatusAll() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Status, 0, len(s.mods))
	for _, m := range s.mods {
		st := Status{ID: m.spec.ID, Version: m.spec.Version, State: m.state, Socket: m.spec.SocketPath, Restarts: m.restarts, LastError: m.lastError, StartedAt: m.startedAt}
		if m.cmd != nil && m.cmd.Process != nil {
			st.PID = m.cmd.Process.Pid
		}
		out = append(out, st)
	}
	return out
}

// StatusHandler serves GET /internal/v1/modules (29 §5).
func (s *Supervisor) StatusHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"modules": s.StatusAll()})
	}
}

// Healthy reports whether every managed module is healthy (readyz aggregation).
func (s *Supervisor) Healthy() bool {
	for _, st := range s.StatusAll() {
		if st.State != StateHealthy {
			return false
		}
	}
	return true
}

// Proxy returns the kernel-side reverse proxy for one module. Client-supplied
// identity headers are stripped; inject must set the verified claims headers
// (and the kernel internal token). A non-healthy module returns 503.
// ProxyLimits controls the kernel->module reverse proxy limits. Zero values
// keep the historical defaults (8 MiB body, no explicit request timeout, the
// process-wide http.Server timeouts). RouteMaxBody maps path prefixes to
// larger/smaller body caps (upload routes can opt in explicitly; see 68 §6).
// RouteTimeout maps path prefixes to a request timeout override. It is needed
// by upload routes that legitimately run for minutes: the kernel HTTP server's
// process-wide ReadTimeout/WriteTimeout stay metered for every ordinary route,
// while a route with an explicit timeout widens the read/write deadlines of its
// own connection for the duration of that bound.
type ProxyLimits struct {
	MaxBody      int64
	RouteMaxBody map[string]int64
	Timeout      time.Duration
	RouteTimeout map[string]time.Duration
}

func (l ProxyLimits) bodyLimit(path string) int64 {
	limit := int64(0)
	longest := ""
	for prefix, v := range l.RouteMaxBody {
		if v > 0 && strings.HasPrefix(path, prefix) && len(prefix) > len(longest) {
			longest, limit = prefix, v
		}
	}
	if limit > 0 {
		return limit
	}
	if l.MaxBody > 0 {
		return l.MaxBody
	}
	return 8 << 20
}

// timeoutFor returns the request timeout for path: the longest RouteTimeout
// prefix match, else the module-wide Timeout, else 0 (the HTTP server keeps
// its process-wide read/write timeouts).
func (l ProxyLimits) timeoutFor(path string) time.Duration {
	timeout := time.Duration(0)
	longest := ""
	for prefix, v := range l.RouteTimeout {
		if v > 0 && strings.HasPrefix(path, prefix) && len(prefix) > len(longest) {
			longest, timeout = prefix, v
		}
	}
	if timeout > 0 {
		return timeout
	}
	return l.Timeout
}

// ExplicitBodyLimit reports whether an operator-configured body cap applies to
// path (the module-wide MaxBody or a RouteMaxBody prefix). The HTTP face uses
// it to keep the process-wide default request cap from pre-empting a module
// proxy route that opted into a larger body; the proxy itself still enforces
// the configured cap (or the historical 8 MiB default).
func (l ProxyLimits) ExplicitBodyLimit(path string) bool {
	if l.MaxBody > 0 {
		return true
	}
	for prefix, v := range l.RouteMaxBody {
		if v > 0 && strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// moduleProxyDeadlineGrace is added on top of a route timeout when widening the
// connection deadlines. The request context is the hard bound; the grace only
// lets the proxy write its timeout response (503) after the bound fires.
const moduleProxyDeadlineGrace = 5 * time.Second

// extendModuleProxyDeadlines widens the http.Server read/write deadlines for
// this one request. It runs only for routes with an explicit proxy timeout, so
// every other route keeps the process-wide server timeouts unchanged.
// ResponseController unwraps middleware writers that implement Unwrap (the
// httpapi access-log recorder does); a writer that hides the connection makes
// this a no-op and the request stays bounded by the context deadline.
func extendModuleProxyDeadlines(w http.ResponseWriter, timeout time.Duration) error {
	deadline := time.Now().Add(timeout + moduleProxyDeadlineGrace)
	rc := http.NewResponseController(w)
	readErr := rc.SetReadDeadline(deadline)
	writeErr := rc.SetWriteDeadline(deadline)
	if readErr != nil {
		return readErr
	}
	return writeErr
}

// Proxy serves the historical module proxy (8 MiB body cap).
func (s *Supervisor) Proxy(id string, inject func(*http.Request)) http.Handler {
	return s.ProxyWithLimits(id, inject, ProxyLimits{})
}

// ProxyWithLimits serves a module proxy with explicit limits.
func (s *Supervisor) ProxyWithLimits(id string, inject func(*http.Request), limits ProxyLimits) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if timeout := limits.timeoutFor(r.URL.Path); timeout > 0 {
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			r = r.WithContext(ctx)
			// The process-wide server timeouts (30 s read / 60 s write) would
			// otherwise abort a large module upload before the route's bound.
			// Only explicitly configured routes reach this branch.
			if err := extendModuleProxyDeadlines(w, timeout); err != nil {
				s.log().Warn("module proxy deadline extension unsupported", "module", id, "err", err)
			}
		}
		st, ok := s.Status(id)
		if !ok || st.State != StateHealthy {
			w.Header().Set("Retry-After", "5")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"module_unavailable","message":"module is not healthy"}}`))
			return
		}
		socket := st.Socket
		target := &url.URL{Scheme: "http", Host: "module", Path: r.URL.Path, RawQuery: r.URL.RawQuery}
		r.Body = http.MaxBytesReader(w, r.Body, limits.bodyLimit(r.URL.Path))
		proxy := &httputil.ReverseProxy{
			Director: func(out *http.Request) {
				stripIdentityHeaders(out.Header)
				if inject != nil {
					inject(out)
				}
				out.URL = target
				out.Host = "module"
			},
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					d := net.Dialer{Timeout: 5 * time.Second}
					return d.DialContext(ctx, "unix", socket)
				},
				MaxIdleConns: 8, IdleConnTimeout: 90 * time.Second,
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				s.log().Warn("module proxy failed", "module", id, "err", err)
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"module_unavailable","message":"module proxy failed"}}`))
			},
		}
		proxy.ServeHTTP(w, r)
	})
}

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// stripIdentityHeaders removes anything a client could use to impersonate a
// caller: identity headers, auth, cookies, forwarding hints and hop-by-hop.
func stripIdentityHeaders(h http.Header) {
	for _, k := range hopHeaders {
		h.Del(k)
	}
	h.Del("Authorization")
	h.Del("Cookie")
	for k := range h {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-atf-") || strings.HasPrefix(lk, "x-forwarded-") || strings.HasPrefix(lk, "x-real-ip") || lk == "x-request-id" || lk == "x-trace-id" {
			h.Del(k)
		}
	}
}

// CommonClaimsHeaders are the canonical kernel-injected identity headers.
var CommonClaimsHeaders = []string{
	"X-Atf-Audience", "X-Atf-Actor-Type", "X-Atf-Actor", "X-Atf-On-Behalf-Of-Type", "X-Atf-On-Behalf-Of",
	"X-Atf-Team", "X-Atf-Project", "X-Atf-Request-Id", "X-Atf-Trace-Id", "X-Atf-Token-Jti", "X-Atf-Issued-At", "X-Atf-Internal-Token",
}

type logWriter struct {
	log    *slog.Logger
	id     string
	stream string
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.log.Info("module log", "module", w.id, "stream", w.stream, "line", strings.TrimSpace(string(p)))
	return len(p), nil
}

// Shutdown stops all modules (reverse startup order is the caller's choice).
func (s *Supervisor) Shutdown() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.mods))
	for id := range s.mods {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		_ = s.Stop(id)
	}
}
