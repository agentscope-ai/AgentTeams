package knowledge

import (
	"context"
	"log/slog"
	"time"
)

// freshness.go implements the projection freshness contract of design
// 1412-02 §5.5: KB reads revalidate the `knowledge_nodes`/`knowledge_edges`
// projection on a TTL of 60s for active scopes and 300s for idle scopes,
// single-flight per scope, and every read response carries a `stale` marker
// while the served rows may lag the backing store. A nightly full rebuild
// catches up every scope.
//
// v1 semantics (documented in 04-验收记录 as well):
//
//   - A scope is "active" while it was read or marked dirty within
//     projectionActiveWindow (5 minutes; the design fixes no window). It cools
//     down to "idle" after that.
//   - Freshness state is process-local. After a restart every scope is
//     unknown (zero lastIndexed) and therefore stale until its first refresh.
//   - Reads record access and, when the scope is stale, schedule one
//     background refresh (single-flight). They keep serving the existing rows
//     and set `stale: true` until the refresh completes (next read clears it).
//   - Memory gateway writes call MarkScopeDirty (through the OnWrite hook in
//     main.go), so a write makes the projection stale immediately regardless
//     of the TTL.
//   - The periodic sweepers reindex only scopes past their TTL (instead of
//     every scope on every tick), and RunNightlyRebuild forces a full rebuild
//     once a day.
const (
	// ProjectionActiveTTL is the read TTL of an active scope (design: "60s
	// active").
	ProjectionActiveTTL = 60 * time.Second
	// ProjectionIdleTTL is the read TTL of an idle scope (design: "300s idle").
	ProjectionIdleTTL = 300 * time.Second

	// projectionActiveWindow is how long a scope still counts as active after
	// its last read or dirty mark. 5 minutes keeps a scope active while a user
	// is browsing its KB and lets it cool down to the idle TTL once abandoned.
	projectionActiveWindow = 5 * time.Minute

	// projectionRefreshTimeout bounds one background refresh.
	projectionRefreshTimeout = 2 * time.Minute
)

// scopeFreshness is the per-scope freshness state guarded by DBSource.freshMu.
type scopeFreshness struct {
	lastIndexed time.Time // wall time of the last completed reindex
	lastAccess  time.Time // last read or dirty mark
	dirty       bool      // memory write since the last reindex
	inflight    bool      // single-flight guard: one refresh per scope
}

// now returns the DBSource clock (UTC), defaulting to time.Now.
func (s *DBSource) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *DBSource) logWarn(msg string, kv ...any) {
	if s.Log != nil {
		s.Log.Warn(msg, kv...)
		return
	}
	slog.Default().Warn(msg, kv...)
}

// MarkScopeDirty flags a scope whose backing store changed (a memory gateway
// write). The next read reports stale and schedules the single-flight
// refresh; the periodic sweepers also pick dirty scopes up.
func (s *DBSource) MarkScopeDirty(scopeID string) {
	s.freshMu.Lock()
	st := s.freshnessLocked(scopeID)
	st.dirty = true
	st.lastAccess = s.now()
	s.freshMu.Unlock()
}

// freshnessLocked returns (creating) the state entry. The caller holds
// freshMu.
func (s *DBSource) freshnessLocked(scopeID string) *scopeFreshness {
	if s.fresh == nil {
		s.fresh = make(map[string]*scopeFreshness)
	}
	st := s.fresh[scopeID]
	if st == nil {
		st = &scopeFreshness{}
		s.fresh[scopeID] = st
	}
	return st
}

// ScopeStale reports whether the projection served for scopeID may lag the
// backing store: never indexed in this process, dirty, or older than the TTL
// (60s active / 300s idle).
func (s *DBSource) ScopeStale(scopeID string) bool {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	return s.scopeStaleLocked(scopeID)
}

func (s *DBSource) scopeStaleLocked(scopeID string) bool {
	st := s.fresh[scopeID]
	if st == nil || st.lastIndexed.IsZero() || st.dirty {
		return true
	}
	ttl := ProjectionIdleTTL
	if s.now().Sub(st.lastAccess) <= projectionActiveWindow {
		ttl = ProjectionActiveTTL
	}
	return s.now().Sub(st.lastIndexed) > ttl
}

// noteAccess records a read access (refreshes the active window).
func (s *DBSource) noteAccess(scopeID string) {
	s.freshMu.Lock()
	st := s.freshnessLocked(scopeID)
	st.lastAccess = s.now()
	s.freshMu.Unlock()
}

// recordIndexed records a completed reindex as the new fresh state. It does
// not clear the single-flight flag: refreshScopeAsync/refreshScopeSync own
// that slot and clear it in endRefresh.
func (s *DBSource) recordIndexed(scopeID string) {
	s.freshMu.Lock()
	st := s.freshnessLocked(scopeID)
	st.lastIndexed = s.now()
	st.dirty = false
	s.freshMu.Unlock()
}

// tryBeginRefresh claims the single-flight slot for scopeID. It returns false
// when another refresh for the scope is already running.
func (s *DBSource) tryBeginRefresh(scopeID string) bool {
	s.freshMu.Lock()
	defer s.freshMu.Unlock()
	st := s.freshnessLocked(scopeID)
	if st.inflight {
		return false
	}
	st.inflight = true
	return true
}

func (s *DBSource) endRefresh(scopeID string, ok bool) {
	s.freshMu.Lock()
	st := s.freshnessLocked(scopeID)
	st.inflight = false
	if ok {
		st.lastIndexed = s.now()
		st.dirty = false
	}
	s.freshMu.Unlock()
}

// refreshScopeAsync starts one background reindex unless a refresh for the
// scope is already in flight (single-flight). Callers must have verified the
// scope is stale. With no object store/indexer configured (fixture sources)
// it is a no-op.
func (s *DBSource) refreshScopeAsync(scopeID string) {
	if s.Indexer == nil || s.Indexer.DB == nil {
		return
	}
	if !s.tryBeginRefresh(scopeID) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), projectionRefreshTimeout)
		defer cancel()
		_, err := s.Indexer.Reindex(ctx, scopeID)
		if err != nil {
			s.logWarn("knowledge projection refresh failed", "scope", scopeID, "err", err.Error())
		}
		s.endRefresh(scopeID, err == nil)
	}()
}

// refreshScopeSync reindexes scopeID synchronously when the single-flight slot
// is free. It reports whether this call performed the refresh.
func (s *DBSource) refreshScopeSync(ctx context.Context, scopeID string) (bool, error) {
	if s.Indexer == nil || s.Indexer.DB == nil {
		return false, nil
	}
	if !s.tryBeginRefresh(scopeID) {
		return false, nil
	}
	_, err := s.Indexer.Reindex(ctx, scopeID)
	s.endRefresh(scopeID, err == nil)
	return true, err
}

// RunNightlyRebuild forces a full reindex of every known scope once a day at
// hour:00 local time (design 1412-02 §5.5: 夜间全量 reindex). It complements
// the TTL read path: scopes nobody reads and scopes whose freshness state was
// lost in a restart are re-projected daily. Failures are logged per scope and
// never stop the run.
func (s *DBSource) RunNightlyRebuild(ctx context.Context, hour int, log *slog.Logger) {
	if s == nil || s.Indexer == nil || s.Indexer.DB == nil {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	for {
		now := s.now()
		next := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
		if !next.After(now) {
			next = next.Add(24 * time.Hour)
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			s.rebuildAllScopes(ctx, log)
		}
	}
}

// rebuildAllScopes reindexes every known scope (PC anchors + already indexed
// scopes + agent owners discovered from object storage). It returns the scope
// ids it attempted, in deterministic order.
func (s *DBSource) rebuildAllScopes(ctx context.Context, log *slog.Logger) []string {
	if log == nil {
		log = slog.Default()
	}
	seen := map[string]bool{}
	ids := make([]string, 0, 16)
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if s.Indexer.Objects != nil {
		if owners, err := s.Indexer.DiscoverAgentOwners(ctx); err == nil {
			for _, owner := range owners {
				add(MakeScope(ScopeAgent, owner))
			}
		} else {
			log.Warn("knowledge nightly rebuild: agent discovery failed", "err", err)
		}
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT anchor_type, anchor_id FROM pc_anchors
UNION
SELECT anchor_type, anchor_id FROM knowledge_nodes`)
	if err != nil {
		log.Warn("knowledge nightly rebuild: scope listing failed", "err", err)
	} else {
		for rows.Next() {
			var typ, id string
			if rows.Scan(&typ, &id) != nil || id == "" {
				continue
			}
			switch ScopeKind(typ) {
			case ScopeHuman, ScopeTeam, ScopeAgent, ScopeProject:
				add(MakeScope(ScopeKind(typ), id))
			}
		}
		rows.Close()
	}
	for _, id := range ids {
		if _, err := s.Indexer.Reindex(ctx, id); err != nil {
			log.Warn("knowledge nightly rebuild scope failed", "scope", id, "err", err)
			continue
		}
		s.recordIndexed(id)
	}
	log.Info("knowledge nightly rebuild finished", "scopes", len(ids))
	return ids
}
