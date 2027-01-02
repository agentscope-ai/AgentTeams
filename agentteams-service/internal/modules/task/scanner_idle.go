package task

import (
	"context"
	"time"
)

func (s *Scanner) idleQuiet() time.Duration {
	if s.IdleQuiet > 0 {
		return s.IdleQuiet
	}
	return 2 * time.Second
}

func (s *Scanner) idleWindow() time.Duration {
	if s.IdleWindow > 0 {
		return s.IdleWindow
	}
	return 600 * time.Second
}

func (s *Scanner) idleEscalateAfter() int {
	if s.IdleEscalateAfter > 0 {
		return s.IdleEscalateAfter
	}
	return 3
}

// scanIdle implements the A4 completion/idle judgement and the stalled
// watchdog (13/30 section 6). Idle means: the team board has no non-terminal
// task and no progress was seen within the quiet window. The idle clock is
// monotonic per epoch; every IdleEscalateAfter full IdleWindow spans writes
// one deduped team.idle_stalled wake so a stalled team is escalated, not
// silently parked.
func (s *Scanner) scanIdle(ctx context.Context, now time.Time, stats *ScanStats) error {
	teams, err := s.Store.TeamIDs(ctx, 500)
	if err != nil {
		return err
	}
	quiet, window, after := s.idleQuiet(), s.idleWindow(), s.idleEscalateAfter()
	for _, team := range teams {
		busy, err := s.Store.TeamBoardBusy(ctx, team)
		if err != nil {
			return err
		}
		progress, err := s.Store.TeamProgress(ctx, team)
		if err != nil {
			return err
		}
		st, err := s.Store.GetTeamIdle(ctx, team)
		if err != nil {
			return err
		}
		fresh := !progress.IsZero() && now.Sub(progress) < quiet
		if busy || fresh {
			// Not idle: drop the epoch and remember the progress point.
			if !st.IdleSince.IsZero() || st.StalledWindows != 0 || st.EscalatedCount != 0 {
				st.IdleSince, st.StalledWindows, st.EscalatedCount, st.EscalatedAt = time.Time{}, 0, 0, time.Time{}
			}
			st.LastProgressAt = progress
			st.UpdatedAt = now
			if err := s.Store.UpsertTeamIdle(ctx, st); err != nil {
				return err
			}
			continue
		}
		if st.IdleSince.IsZero() {
			st.IdleSince = now
		}
		// Progress after the epoch start restarts the monotonic clock.
		if !progress.IsZero() && progress.After(st.IdleSince) {
			st.IdleSince = now
			st.StalledWindows, st.EscalatedCount, st.EscalatedAt = 0, 0, time.Time{}
		}
		st.LastProgressAt = progress
		st.StalledWindows = int(now.Sub(st.IdleSince) / window)
		if st.StalledWindows >= (st.EscalatedCount+1)*after {
			key := "team.idle_stalled:" + team + ":" + st.IdleSince.UTC().Format(time.RFC3339)
			ok, err := s.wake(ctx, key, "", "", "team.idle_stalled", map[string]any{
				"team_id": team, "idle_since": st.IdleSince.UTC(), "stalled_windows": st.StalledWindows,
			}, now)
			if err != nil {
				return err
			}
			if ok {
				stats.IdleEscalations++
				st.EscalatedAt = now
				st.EscalatedCount++
			}
		}
		st.UpdatedAt = now
		if err := s.Store.UpsertTeamIdle(ctx, st); err != nil {
			return err
		}
		if st.StalledWindows == 0 && !st.IdleSince.IsZero() {
			stats.IdleTeams++
		}
	}
	return nil
}
