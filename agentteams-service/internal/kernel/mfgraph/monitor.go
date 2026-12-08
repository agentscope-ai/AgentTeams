package mfgraph

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// DefaultMonitorInterval is the host-side readiness poll period. The module's
// /readyz is cheap (DB/storage/outbox-table checks) and it is the only way to
// see checks.outbox=stalled, which still answers HTTP 200 (MFGraph memo
// §4.7): the kernel must read the body, not just the status code.
const DefaultMonitorInterval = 30 * time.Second

// monitorTimeout bounds one /readyz request.
const monitorTimeout = 5 * time.Second

// OutboxStatus is the optional "outbox" object of /readyz when the module's
// forwarder is stalled.
type OutboxStatus struct {
	Pending         int    `json:"pending"`
	OldestPendingAt string `json:"oldest_pending_at,omitempty"`
	StalledSince    string `json:"stalled_since,omitempty"`
	LastError       string `json:"last_error,omitempty"`
}

// ReadyReport is the parsed module /readyz body. The module may add fields;
// unknown keys are ignored so a module update cannot break the host monitor.
type ReadyReport struct {
	Status  string            `json:"status"`
	Version string            `json:"version,omitempty"`
	Checks  map[string]string `json:"checks,omitempty"`
	Outbox  *OutboxStatus     `json:"outbox,omitempty"`
	Details map[string]any    `json:"details,omitempty"`
}

// MonitorStatus is the last observed module readiness state.
type MonitorStatus struct {
	Ready       bool
	Stalled     bool
	Status      string
	Version     string
	Outbox      *OutboxStatus
	LastError   string
	LastChecked time.Time
}

// Monitor polls the module /readyz over its UDS and logs its state. It is
// deliberately not wired into the service /readyz: an optional module being
// down must not degrade the whole platform (task book W5 risk table), so the
// signal goes to kernel logs (and StalledHook, for an auditor/alerter).
type Monitor struct {
	// Socket is the module UDS path.
	Socket string
	// Interval is the poll period (0 = DefaultMonitorInterval).
	Interval time.Duration
	// Log is the kernel logger (nil = slog.Default).
	Log *slog.Logger
	// StalledHook, when set, is called when the module transitions into
	// "outbox stalled" (and gets the fresh status).
	StalledHook func(MonitorStatus)

	mu          sync.Mutex
	status      MonitorStatus
	lastState   string
	initialized bool
}

// Run polls immediately and then every Interval until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	interval := m.Interval
	if interval <= 0 {
		interval = DefaultMonitorInterval
	}
	m.tick(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.tick(ctx)
		}
	}
}

// Tick probes the module once and records/logs the result. It is exported so
// tests (and an operator-triggered health command) can probe without a
// goroutine; transport/decode failures are returned, HTTP responses are not
// errors (503 carries details that the state records).
func (m *Monitor) Tick(ctx context.Context) error {
	return m.tick(ctx)
}

// Status returns the last observed state.
func (m *Monitor) Status() MonitorStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.status
	if st.Outbox != nil {
		cp := *st.Outbox
		st.Outbox = &cp
	}
	return st
}

func (m *Monitor) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func (m *Monitor) tick(ctx context.Context) error {
	now := time.Now().UTC()
	report, code, err := fetchReady(ctx, m.Socket)
	if err != nil {
		m.record(MonitorStatus{LastError: err.Error(), LastChecked: now}, "unreachable")
		m.log().Warn("mfgraph readiness probe failed", "socket", m.Socket, "err", err)
		return err
	}
	st := MonitorStatus{
		Status:      report.Status,
		Version:     report.Version,
		Outbox:      report.Outbox,
		LastChecked: now,
	}
	state := "ready-ok"
	if report.Checks != nil && report.Checks["outbox"] == "stalled" {
		st.Stalled = true
		state = "ready-stalled"
	}
	switch code {
	case http.StatusOK:
		st.Ready = report.Status == "" || strings.EqualFold(report.Status, "ready")
	default:
		st.Ready = false
		state = "not-ready"
	}
	changed := m.record(st, state)

	switch state {
	case "not-ready":
		// Not-ready is an alert condition: report it on every tick so it stays
		// visible while the condition persists.
		m.log().Warn("mfgraph module not ready",
			"http_status", code, "status", report.Status,
			"check", detailString(report.Details, "check"), "reason", detailString(report.Details, "reason"),
			"missing", detailString(report.Details, "missing"))
	case "ready-stalled":
		// The module keeps serving writes while its forwarder is stuck; the
		// only host-side signal is this body field (the HTTP status stays 200).
		if changed {
			m.log().Error("mfgraph module outbox stalled: the module cannot write the host outbox table; /readyz stays 200 but later events queue behind the stuck row",
				"pending", outboxInt(report.Outbox, func(o *OutboxStatus) int { return o.Pending }),
				"oldest_pending_at", outboxString(report.Outbox, func(o *OutboxStatus) string { return o.OldestPendingAt }),
				"stalled_since", outboxString(report.Outbox, func(o *OutboxStatus) string { return o.StalledSince }),
				"last_error", outboxString(report.Outbox, func(o *OutboxStatus) string { return o.LastError }))
			if m.StalledHook != nil {
				m.StalledHook(m.Status())
			}
		}
	case "ready-ok":
		if report.Checks == nil || report.Checks["outbox"] == "" {
			if changed {
				m.log().Warn("mfgraph /readyz has no checks.outbox value; the outbox cannot be verified from the body", "checks", report.Checks)
			}
		} else if changed {
			m.log().Info("mfgraph module ready (outbox ok)", "version", report.Version)
		}
	}
	return nil
}

// record stores the status and reports whether the coarse state changed.
func (m *Monitor) record(st MonitorStatus, state string) (changed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	changed = !m.initialized || m.lastState != state
	m.status = st
	m.lastState = state
	m.initialized = true
	return changed
}

// fetchReady GETs /readyz over the module UDS and parses the body. Both 200
// and 503 bodies are returned (503 carries the not-ready details); transport
// or JSON errors are returned as errors.
func fetchReady(ctx context.Context, socket string) (*ReadyReport, int, error) {
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: monitorTimeout}
			return d.DialContext(ctx, "unix", socket)
		},
	}, Timeout: monitorTimeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://module/readyz", nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("mfgraph: read /readyz: %w", err)
	}
	var report ReadyReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("mfgraph: parse /readyz: %w", err)
	}
	return &report, resp.StatusCode, nil
}

// probeReady is the simple liveness gate used by Runtime.ReadyWait: any 2xx
// /readyz response counts.
func probeReady(ctx context.Context, socket string) error {
	report, code, err := fetchReady(ctx, socket)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("mfgraph: /readyz returned HTTP %d (%s)", code, report.Status)
	}
	return nil
}

func detailString(details map[string]any, key string) any {
	if details == nil {
		return nil
	}
	return details[key]
}

func detailAny(details map[string]any, key string) any { return detailString(details, key) }

func outboxInt(o *OutboxStatus, f func(*OutboxStatus) int) int {
	if o == nil {
		return 0
	}
	return f(o)
}

func outboxString(o *OutboxStatus, f func(*OutboxStatus) string) string {
	if o == nil {
		return ""
	}
	return f(o)
}
