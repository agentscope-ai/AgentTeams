// Package reconcile implements the R3-2 P4 (0.5c S1) ServiceReconcileDriver:
// a poll-based replacement for the CR watch event source. The driver
// fetches GET /internal/v1/reconcile/snapshot from the service, diffs the
// resource state vector against the last seen one, and dispatches an
// intent for every new/changed/deleted resource to
// POST /internal/v1/reconcile/intents (ops.outbox "reconcile" events).
//
// The first poll after a restart dispatches every resource once (full
// reconcile), matching the CR-watch startup behavior. A poll returning
// the same snapshot dispatches nothing, so the driver is idempotent
// under re-polling; delivery deduplication is the outbox's job.
package reconcile

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Entry is one resource's reconcile-visible state.
type Entry struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Generation int64  `json:"generation"`
}

// Snapshot is the service resource state vector.
type Snapshot struct {
	Workers  []Entry `json:"workers"`
	Teams    []Entry `json:"teams"`
	Humans   []Entry `json:"humans"`
	Managers []Entry `json:"managers"`
}

// Intent is one dispatched reconcile intent.
type Intent struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Generation int64  `json:"generation"`
	Reason     string `json:"reason"`
}

// Dispatcher delivers reconcile intents to the service.
type Dispatcher interface {
	Dispatch(ctx context.Context, intent Intent) error
}

// Client fetches the reconcile snapshot from the service.
type Client struct {
	baseURL string
	token   string
	client  *http.Client
	seq     atomic.Uint64
	now     func() time.Time
}

// NewClient builds a snapshot client. Callers must supply a non-empty
// service URL and the shared internal token.
func NewClient(serviceURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(serviceURL), "/"),
		token:   strings.TrimSpace(token),
		client:  &http.Client{Timeout: 10 * time.Second},
		now:     time.Now,
	}
}

func (c *Client) requestID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%d-%s", prefix, c.seq.Add(1), hex.EncodeToString(b[:]))
}

func (c *Client) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	if c.baseURL == "" || c.token == "" {
		return 0, nil, fmt.Errorf("reconcile service backend is not configured (service URL and internal token are required)")
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("build reconcile request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-AT-Timestamp", c.now().UTC().Format(time.RFC3339))
	req.Header.Set("X-AT-Request-Id", c.requestID("reconcile"))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("reconcile service request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("read reconcile service response: %w", err)
	}
	return resp.StatusCode, raw, nil
}

// FetchSnapshot returns the current resource state vector.
func (c *Client) FetchSnapshot(ctx context.Context) (*Snapshot, error) {
	status, raw, err := c.do(ctx, http.MethodGet, "/internal/v1/reconcile/snapshot", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("reconcile snapshot: HTTP %d: %s", status, strings.TrimSpace(string(raw)))
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, fmt.Errorf("decode reconcile snapshot: %w", err)
	}
	return &snap, nil
}

// HTTPDispatcher delivers intents via POST /internal/v1/reconcile/intents.
type HTTPDispatcher struct {
	client *Client
}

// NewHTTPDispatcher builds a dispatcher over the same client.
func NewHTTPDispatcher(client *Client) *HTTPDispatcher {
	return &HTTPDispatcher{client: client}
}

func (d *HTTPDispatcher) Dispatch(ctx context.Context, intent Intent) error {
	raw, err := json.Marshal(intent)
	if err != nil {
		return fmt.Errorf("marshal reconcile intent: %w", err)
	}
	status, resp, err := d.client.do(ctx, http.MethodPost, "/internal/v1/reconcile/intents", raw)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("dispatch reconcile intent %s/%s: HTTP %d: %s", intent.Kind, intent.Name, status, strings.TrimSpace(string(resp)))
	}
	return nil
}

// Driver polls the snapshot and dispatches change intents.
type Driver struct {
	client     *Client
	dispatcher Dispatcher
	interval   time.Duration

	mu   sync.Mutex
	seen map[string]int64 // "Kind/Name" -> generation
}

// NewDriver builds a driver. interval <= 0 defaults to 15s.
func NewDriver(client *Client, dispatcher Dispatcher, interval time.Duration) *Driver {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	return &Driver{client: client, dispatcher: dispatcher, interval: interval, seen: map[string]int64{}}
}

// Run polls until ctx is done. Poll errors are returned to the caller of
// PollOnce; Run logs and continues so a transient service outage does
// not kill the driver.
func (d *Driver) Run(ctx context.Context, logErr func(error)) {
	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()
	for {
		if err := d.PollOnce(ctx); err != nil && logErr != nil {
			logErr(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// PollOnce fetches one snapshot and dispatches intents for every entry
// that is new, changed (generation advanced) or deleted since the last
// poll. Dispatch failures abort the poll before the state is committed,
// so a failed intent is retried on the next poll.
func (d *Driver) PollOnce(ctx context.Context) error {
	snap, err := d.client.FetchSnapshot(ctx)
	if err != nil {
		return err
	}
	intents := d.diff(snap)
	for _, intent := range intents {
		if err := d.dispatcher.Dispatch(ctx, intent); err != nil {
			return err
		}
	}
	d.commit(snap)
	return nil
}

func (d *Driver) diff(snap *Snapshot) []Intent {
	var intents []Intent
	present := map[string]int64{}
	for _, group := range [][]Entry{snap.Workers, snap.Teams, snap.Humans, snap.Managers} {
		for _, e := range group {
			key := e.Kind + "/" + e.Name
			present[key] = e.Generation
			prev, ok := d.seen[key]
			switch {
			case !ok:
				intents = append(intents, Intent{Kind: e.Kind, Name: e.Name, Generation: e.Generation, Reason: "new"})
			case e.Generation != prev:
				intents = append(intents, Intent{Kind: e.Kind, Name: e.Name, Generation: e.Generation, Reason: "changed"})
			}
		}
	}
	for key, gen := range d.seen {
		if _, ok := present[key]; !ok {
			kind, name, _ := strings.Cut(key, "/")
			intents = append(intents, Intent{Kind: kind, Name: name, Generation: gen, Reason: "deleted"})
		}
	}
	return intents
}

func (d *Driver) commit(snap *Snapshot) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen = map[string]int64{}
	for _, group := range [][]Entry{snap.Workers, snap.Teams, snap.Humans, snap.Managers} {
		for _, e := range group {
			d.seen[e.Kind+"/"+e.Name] = e.Generation
		}
	}
}
