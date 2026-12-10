package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"monAI/internal/config"
	"monAI/internal/model"
	"monAI/internal/store"
)

// Scheduler executes pending reset verifications using the persistent schedule
// table. Nothing here relies on in-memory timers for correctness.
type Scheduler struct {
	e *Engine
}

// NewScheduler builds a scheduler bound to an engine.
func NewScheduler(e *Engine) *Scheduler { return &Scheduler{e: e} }

// verifyStatus is the outcome of verifying one due schedule.
type verifyStatus int

const (
	// verifyNotYet: no evidence either way; retry the check later.
	verifyNotYet verifyStatus = iota
	// verifyConfirmed: the reset was observed and recorded.
	verifyConfirmed
	// verifySuperseded: the tracked boundary moved on without a whole-window
	// jump, so no future poll can add evidence; close the check.
	verifySuperseded
)

// PendingCount returns the number of pending reset verifications.
func (s *Scheduler) PendingCount(ctx context.Context) (int, error) {
	return s.e.db.PendingScheduleCount(ctx)
}

// DueSchedules exposes due rows (used by tests).
func (s *Scheduler) DueSchedules(ctx context.Context, now time.Time, limit int) ([]store.Schedule, error) {
	return s.e.db.DueSchedules(ctx, now.Unix(), limit)
}

// RunDue processes every due reset verification and returns how many it ran.
// A verification is only allowed to confirm a reset when provider evidence
// supports it; otherwise it is retried with exponential backoff until the
// attempt cap, then abandoned.
func (s *Scheduler) RunDue(ctx context.Context) (int, error) {
	now := s.e.Now()
	// Record the pass even when nothing is due: /health reports how recently
	// the scheduler actually executed, and "never" would hide a stalled loop.
	if err := s.e.db.SetSchedulerRun(ctx, now); err != nil {
		s.e.log.Warn("record scheduler run failed", "err", err)
	}
	due, err := s.e.db.DueSchedules(ctx, now.Unix(), 50)
	if err != nil {
		return 0, err
	}
	// Group by account: a single refresh serves every due window of that
	// account. Fetching once per due row would multiply provider traffic by
	// the number of windows whenever several come due together.
	type group struct {
		providerID string
		accountID  string
		scheds     []store.Schedule
	}
	groups := make(map[string]*group, len(due))
	order := make([]string, 0, len(due))
	for _, sched := range due {
		key := model.AccountKey(sched.ProviderID, sched.AccountID)
		g := groups[key]
		if g == nil {
			g = &group{providerID: sched.ProviderID, accountID: sched.AccountID}
			groups[key] = g
			order = append(order, key)
		}
		g.scheds = append(g.scheds, sched)
	}
	ran := 0
	for _, key := range order {
		g := groups[key]
		acct, ok := s.account(g.providerID, g.accountID)
		if !ok {
			for _, sched := range g.scheds {
				_ = s.e.db.CloseSchedule(ctx, sched.ID, "abandoned")
			}
			continue
		}
		// Capture pre-refresh state: the refresh overwrites it, and reset
		// evidence must compare against what we knew before this check.
		before, err := s.e.db.QuotaStatesFor(ctx, g.providerID, g.accountID)
		if err != nil {
			for _, sched := range g.scheds {
				s.retry(ctx, sched, err)
			}
			continue
		}
		res := s.e.RefreshAccount(ctx, acct)
		ran++
		if res.Err != nil {
			for _, sched := range g.scheds {
				s.retry(ctx, sched, res.Err)
			}
			continue
		}
		for _, sched := range g.scheds {
			status, err := s.verify(ctx, sched, res.Snapshot, findState(before, sched.QuotaID))
			if err != nil {
				s.e.log.Error("reset verification failed", "provider", sched.ProviderID, "account", sched.AccountID, "quota", sched.QuotaID, "err", err)
				s.retry(ctx, sched, err)
				continue
			}
			switch status {
			case verifyConfirmed:
				if err := s.e.db.CloseSchedule(ctx, sched.ID, "confirmed"); err != nil {
					s.e.log.Error("close schedule failed", "err", err)
				}
			case verifySuperseded:
				if err := s.e.db.CloseSchedule(ctx, sched.ID, "superseded"); err != nil {
					s.e.log.Error("close schedule failed", "err", err)
				}
			default:
				s.retry(ctx, sched, errors.New("reset not yet observable"))
			}
		}
	}
	return ran, nil
}

// verify decides whether a due schedule's reset actually happened using the
// freshly fetched snapshot.
//
// Confirmation requires positive evidence:
//   - the reset instant advanced past the one this check superseded by at
//     least a whole window and the quota is back to a usable state, OR
//   - remaining quota recovered sharply compared to the last observation.
//
// A missing timestamp, an unchanged window, or a boundary that merely slid
// forward with the clock is explicitly NOT confirmation. When the provider
// reports an instant past the expected one without a whole-window jump, the
// check is superseded: no future poll can add evidence for a boundary that has
// already moved on.
func (s *Scheduler) verify(ctx context.Context, sched store.Schedule, snap *model.Snapshot, prevState *store.QuotaState) (verifyStatus, error) {
	if snap == nil {
		return verifyNotYet, errors.New("no snapshot")
	}
	var q *model.Quota
	for i := range snap.Quotas {
		if snap.Quotas[i].ID == sched.QuotaID {
			q = &snap.Quotas[i]
			break
		}
	}
	if q == nil {
		return verifyNotYet, fmt.Errorf("quota %q missing from response", sched.QuotaID)
	}
	if q.Status != model.StatusAvailable {
		return verifyNotYet, fmt.Errorf("quota status %s", q.Status)
	}
	reason := ""
	resetAt := time.Unix(sched.ExpectedResetAt, 0).UTC()
	// The instant a reported one would supersede: the last observed reset
	// instant, falling back to the expected one.
	supersededAt := sched.ExpectedResetAt
	window := int64(0)
	if prevState != nil {
		window = prevState.WindowSeconds
		if prevState.ResetsAt != nil {
			supersededAt = prevState.ResetsAt.Unix()
		}
	}
	if window <= 0 {
		window = q.WindowSeconds
	}
	if q.ResetsAt != nil && resetInstantAdvanced(supersededAt, q.ResetsAt.Unix(), window) {
		reason = "reset instant advanced"
		resetAt = *q.ResetsAt
	} else if prevState != nil && prevState.RemainingPercent != nil && q.RemainingPercent != nil &&
		*q.RemainingPercent-*prevState.RemainingPercent >= 40 {
		reason = "remaining quota recovered sharply"
	}
	if reason == "" {
		// No confirmation evidence, but the boundary this check was armed for
		// has already moved on. Sliding windows advance by about one poll
		// interval, never by a whole window, so waiting cannot help.
		if q.ResetsAt != nil && q.ResetsAt.Unix() > sched.ExpectedResetAt {
			return verifySuperseded, nil
		}
		return verifyNotYet, nil
	}
	// Recovery-based confirmation can arrive without any reset instant.
	var newResetAt *int64
	if q.ResetsAt != nil {
		newResetAt = new(q.ResetsAt.Unix())
	}
	ev := resetEvidence{
		NewResetAt: newResetAt,
		NewUsed:    q.RemainingPercent,
		Reason:     reason,
	}
	if prevState != nil && prevState.ResetsAt != nil {
		ev.PrevResetAt = new(prevState.ResetsAt.Unix())
	}
	if prevState != nil {
		ev.PrevUsed = prevState.RemainingPercent
	}
	evidence, _ := json.Marshal(ev)
	eventKey := fmt.Sprintf("%s:%s:%s:%d", sched.ProviderID, sched.AccountID, sched.QuotaID, resetAt.Unix())
	inserted, err := s.e.db.InsertResetEvent(ctx, eventKey, sched.ProviderID, sched.AccountID, sched.QuotaID, q.Name, resetAt, s.e.Now(), string(evidence))
	if err != nil {
		return verifyNotYet, err
	}
	_ = s.e.db.MarkQuotaReset(ctx, sched.ProviderID, sched.AccountID, sched.QuotaID, resetAt, "normal")
	if inserted && s.e.cfg.Alerts.Reset {
		acct, _ := s.account(sched.ProviderID, sched.AccountID)
		payload, _ := json.Marshal(map[string]any{
			"quota_id": sched.QuotaID, "quota_name": q.Name, "reset_at": resetAt.Unix(), "reason": reason,
		})
		s.e.enqueueNotification(ctx, "reset", acct, sched.QuotaID, eventKey, payload)
		s.e.log.Info("reset verified", "provider", sched.ProviderID, "account", sched.AccountID, "quota", sched.QuotaID, "reason", reason)
	}
	return verifyConfirmed, nil
}

// findState returns a copy of the matching quota state, or nil.
func findState(states []store.QuotaState, quotaID string) *store.QuotaState {
	for i := range states {
		if states[i].QuotaID == quotaID {
			cp := states[i]
			return &cp
		}
	}
	return nil
}

func (s *Scheduler) retry(ctx context.Context, sched store.Schedule, cause error) {
	attempts := sched.Attempts + 1
	if attempts > s.e.cfg.Sched.RetryMaxAttempts {
		if err := s.e.db.CloseSchedule(ctx, sched.ID, "abandoned"); err != nil {
			s.e.log.Error("abandon schedule failed", "err", err)
		}
		s.e.log.Warn("reset verification abandoned after max attempts",
			"provider", sched.ProviderID, "account", sched.AccountID, "quota", sched.QuotaID, "attempts", attempts, "reason", cause)
		return
	}
	next := s.e.Now().Add(s.e.Backoff(attempts))
	if err := s.e.db.ReschedulePending(ctx, sched.ID, next.Unix(), attempts); err != nil {
		s.e.log.Error("reschedule failed", "err", err)
	}
}

// account resolves a configured enabled account.
func (s *Scheduler) account(providerID, accountID string) (config.AccountConfig, bool) {
	for _, a := range s.e.cfg.EnabledAccounts() {
		if a.ProviderID == providerID && a.ID == accountID {
			return a, true
		}
	}
	return config.AccountConfig{}, false
}

// ReconcileOnStartup rebuilds schedules after a restart and recovers resets
// that happened while offline. For every account with a stored snapshot, it
// schedules the next expected reset and compares the previous stored reset
// instant against the fresh fetch performed by the caller.
func (s *Scheduler) ReconcileOnStartup(ctx context.Context, snaps []*model.Snapshot) error {
	now := s.e.Now()
	for _, snap := range snaps {
		acct, ok := s.account(snap.ProviderID, snap.AccountID)
		if !ok {
			continue
		}
		states, err := s.e.db.QuotaStatesFor(ctx, snap.ProviderID, snap.AccountID)
		if err != nil {
			return err
		}
		byID := map[string]store.QuotaState{}
		for _, st := range states {
			byID[st.QuotaID] = st
		}
		for _, q := range snap.Quotas {
			if q.ResetsAt == nil {
				continue
			}
			if q.ResetsAt.After(now) {
				grace := time.Duration(s.e.cfg.Sched.GraceSeconds) * time.Second
				next := q.ResetsAt.Add(grace)
				if err := s.e.db.UpsertSchedule(ctx, store.Schedule{
					ProviderID:      snap.ProviderID,
					AccountID:       snap.AccountID,
					QuotaID:         q.ID,
					ExpectedResetAt: q.ResetsAt.Unix(),
					NextCheckAt:     next.Unix(),
				}); err != nil {
					return err
				}
				continue
			}
			// Reset instant already in the past: a reset likely happened while
			// offline. Only announce when explicitly enabled and the stored
			// instant is newer than the last confirmed one.
			st, had := byID[q.ID]
			if !had || st.LastResetAt == nil || st.LastResetAt.Unix() == q.ResetsAt.Unix() {
				continue
			}
			if !s.e.cfg.Alerts.MissedResets {
				continue
			}
			age := now.Sub(*q.ResetsAt)
			if age > 24*time.Hour {
				continue // too old to be useful
			}
			s.e.log.Info("scheduling verification for reset that occurred while offline",
				"provider", snap.ProviderID, "account", snap.AccountID, "quota", q.ID)
			if err := s.e.db.UpsertSchedule(ctx, store.Schedule{
				ProviderID:      snap.ProviderID,
				AccountID:       snap.AccountID,
				QuotaID:         q.ID,
				ExpectedResetAt: q.ResetsAt.Unix(),
				NextCheckAt:     now.Unix(),
			}); err != nil {
				return err
			}
			_ = acct
		}
	}
	return nil
}

// SortedStates is a helper returning quota states ordered deterministically.
func SortedStates(in []store.QuotaState) []store.QuotaState {
	out := make([]store.QuotaState, len(in))
	copy(out, in)
	sort.Slice(out, func(i, j int) bool { return out[i].QuotaID < out[j].QuotaID })
	return out
}
