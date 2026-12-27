package powercontext

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/kernel/module"
)

// Module is the kernel lifecycle wrapper for the pinned PowerContext bundle.
// It starts/stops the adapter but does not proxy routes; the kernel proxy is a
// separate layer.
//
// Trust boundary: the adapter is kernel-supervised infrastructure and is
// spawned with the service's full environment. The PowerContext child it
// launches only sees the allowlisted child_env (see adapter.py); kernel DB
// DSNs and the internal token never cross that boundary.
type Module struct {
	Dir      string
	Python   string
	Socket   string
	Env      []string
	StopWait time.Duration
	Logger   *slog.Logger // optional; defaults to slog.Default()

	mu  sync.Mutex
	cmd *adapterProcess
}

// adapterProcess owns one adapter cmd and its single Wait call, so both the
// exit observer and Stop can observe termination without double-Waiting.
type adapterProcess struct {
	cmd      *exec.Cmd
	waitOnce sync.Once
	waitErr  error
	done     chan struct{} // closed once wait() has completed
}

func (a *adapterProcess) wait() error {
	a.waitOnce.Do(func() { a.waitErr = a.cmd.Wait() })
	return a.waitErr
}

func (m *Module) log() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.Default()
}

func (m *Module) ID() string { return "powercontext" }

// SetDir points the module at another installed bundle directory (module
// update activation). Start/Stop use the current value under the module lock.
func (m *Module) SetPython(python string) {
	m.mu.Lock()
	m.Python = python
	m.mu.Unlock()
}

func (m *Module) SetDir(dir string) {
	m.mu.Lock()
	m.Dir = dir
	m.mu.Unlock()
}

func (m *Module) Init(ctx context.Context) error {
	if m.Dir == "" || m.Python == "" || m.Socket == "" {
		return errors.New("powercontext: dir, python and socket are required")
	}
	if !filepath.IsAbs(m.Python) {
		return errors.New("powercontext: python must be absolute")
	}
	if !filepath.IsAbs(m.Socket) {
		return errors.New("powercontext: socket must be absolute")
	}
	if _, err := os.Stat(filepath.Join(m.Dir, "adapter.py")); err != nil {
		return fmt.Errorf("powercontext: adapter.py: %w", err)
	}
	st, err := os.Stat(m.Python)
	if err != nil {
		return fmt.Errorf("powercontext: python %q is missing (the service image must ship the pinned PC runtime): %w", m.Python, err)
	}
	if st.IsDir() || st.Mode()&0o111 == 0 {
		return fmt.Errorf("powercontext: python %q is not executable", m.Python)
	}
	return nil
}

func (m *Module) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != nil {
		return errors.New("powercontext: already started")
	}
	// The adapter is supervised by this module, not by ctx: main passes its
	// signal ctx here, and a CommandContext would SIGKILL the adapter on
	// shutdown while the PC child (own session) is orphaned. Stop owns the
	// group-signal semantics (SIGTERM -> grace -> SIGKILL).
	cmd := exec.Command(m.Python, "adapter.py")
	cmd.Dir = m.Dir
	cmd.Env = append(os.Environ(), m.Env...)
	cmd.Env = append(cmd.Env, "AGENTTEAMS_POWERCONTEXT_SOCKET="+m.Socket)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("powercontext: start adapter: %w", err)
	}
	ap := &adapterProcess{cmd: cmd, done: make(chan struct{})}
	m.cmd = ap
	go func() {
		defer close(ap.done)
		if ap.wait() == nil {
			return
		}
		m.mu.Lock()
		// Stop already detached the process (graceful shutdown): the exit is
		// expected and must stay quiet.
		unexpected := m.cmd == ap
		if unexpected {
			m.cmd = nil
		}
		m.mu.Unlock()
		if unexpected {
			// Adapter died on its own: make it loud and allow Start again.
			m.log().Error("powercontext: adapter exited unexpectedly", "err", ap.waitErr)
			// TODO: no automatic restart policy yet; operators restart the
			// service (or this module) after an unexpected adapter exit.
		}
	}()
	return nil
}

func (m *Module) Stop(ctx context.Context) error {
	m.mu.Lock()
	ap := m.cmd
	m.cmd = nil
	m.mu.Unlock()
	if ap == nil || ap.cmd.Process == nil {
		// Never started, or already gone (the process being absent IS a
		// successful stop; the observer logged the failure if unexpected).
		return nil
	}
	// Group signal: the adapter forwards SIGTERM to the PC child.
	_ = syscall.Kill(-ap.cmd.Process.Pid, syscall.SIGTERM)
	wait := m.StopWait
	if wait <= 0 {
		wait = 10 * time.Second
	}
	select {
	case <-ap.done:
		// Exited by signal (killed/terminated) or on its own: success.
		return nil
	case <-time.After(wait):
		_ = syscall.Kill(-ap.cmd.Process.Pid, syscall.SIGKILL)
		<-ap.done
		return fmt.Errorf("powercontext: adapter did not stop within %s", wait)
	case <-ctx.Done():
		_ = syscall.Kill(-ap.cmd.Process.Pid, syscall.SIGKILL)
		return ctx.Err()
	}
}

func (m *Module) Health(ctx context.Context) module.Health {
	conn, err := net.DialTimeout("unix", m.Socket, time.Second)
	if err != nil {
		return module.Health{Status: module.StatusDown, Detail: "socket unavailable"}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("GET /health/ready HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")); err != nil {
		return module.Health{Status: module.StatusDown, Detail: "health write failed"}
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil || n == 0 {
		return module.Health{Status: module.StatusDown, Detail: "health read failed"}
	}
	if strings.HasPrefix(string(buf[:n]), "HTTP/1.1 200") || strings.HasPrefix(string(buf[:n]), "HTTP/1.0 200") {
		return module.Health{Status: module.StatusOK, Detail: "ready"}
	}
	return module.Health{Status: module.StatusDegraded, Detail: "not ready"}
}

var _ module.Module = (*Module)(nil)
