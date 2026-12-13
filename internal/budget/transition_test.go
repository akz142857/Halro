package budget

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
)

func TestRejectedTransitionsLeaveReplayablePrefix(t *testing.T) {
	for _, name := range []string{"normal", "settle-twice", "start-twice", "settle-unstarted", "changed-request", "changed-price", "changed-key", "restart", "estimated-without-cost-flag", "finalize-twice"} {
		t.Run(name, func(t *testing.T) {
			m, st, closeLog := newTestManager(t)
			defer closeLog()
			ctx := context.Background()
			req, err := m.BeginRequestDetailed(ctx, "p", "key1", "req_a", "model")
			if err != nil {
				t.Fatal(err)
			}
			a, err := m.ReserveLeaseDetailed(ctx, req, 100, LeaseSpec{Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: 43, PreparedInputTokens: 3, PreparedOutputTokens: 20, PriceSnapshot: testPriceSnapshot(t, domain.BillingModeMetered), TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, AttemptMetadata{DeploymentID: "dep_test"})
			if err != nil {
				t.Fatal(err)
			}
			if name != "settle-unstarted" {
				if err = m.MarkStarted(ctx, a); err != nil {
					t.Fatal(err)
				}
			}
			charge := Settlement{Outcome: "success", ProviderInputTokens: 10, ProviderOutputTokens: 5, CommittedMicrosUSD: 20}
			switch name {
			case "changed-request":
				a.RequestID = "req_b"
			case "changed-key":
				a.KeyID = "key2"
			case "changed-price":
				*a.PriceSnapshot.InputMicrosPerMillion = 2000000
				charge.CommittedMicrosUSD = 30
			case "estimated-without-cost-flag":
				charge.TokenEstimated = true
			}
			switch name {
			case "restart":
				err = m.RecoverPendingLeases(ctx)
				if err == nil {
					err = m.RecoverPendingLeases(ctx)
				}
			case "start-twice":
				err = m.MarkStarted(ctx, a)
			default:
				err = m.Settle(ctx, a, charge)
				if name == "settle-twice" && err == nil {
					err = m.Settle(ctx, a, charge)
				}
				if name == "finalize-twice" && err == nil {
					if err = m.Finalize(ctx, req, "success"); err == nil {
						err = m.Finalize(ctx, req, "success")
					}
				}
			}
			switch name {
			case "normal", "restart", "estimated-without-cost-flag":
				if err != nil {
					t.Fatal(err)
				}
			default:
				if err == nil {
					t.Fatal("illegal transition accepted")
				}
			}
			fresh := ledger.NewState()
			var rows, finals int
			var last ledger.Event
			_, replayErr := m.log.Replay(ledger.Watermark{}, func(r ledger.Record) error {
				if r.Event.Kind == ledger.EventAttemptSettled {
					rows++
					last = r.Event
				}
				if r.Event.Kind == ledger.EventRequestFinalized {
					finals++
				}
				return fresh.Apply(r)
			})
			balance := st.Balance("p", req.Period.ID, req.Period.TimezoneVersion)
			t.Logf("callErr=%v replayErr=%v settled=%d final=%d request=%q key=%q paid=%d tokenEst=%v costEst=%v", err, replayErr, rows, finals, last.RequestID, last.KeyID, balance.CommittedMicrosUSD, last.TokenEstimated, last.CostEstimated)
			if replayErr != nil || rows > 1 || finals > 1 || rows > 0 && (last.RequestID != "req_a" || last.KeyID != "key1" || last.TokenEstimated && !last.CostEstimated) || name == "settle-unstarted" && balance.CommittedMicrosUSD != 0 {
				t.Error("invariant violated")
			}
		})
	}
}

func TestRecoveryClosesAttributedRequests(t *testing.T) {
	for _, stage := range []string{"interrupted", "premature", "legacy"} {
		m, st, closeLog := newTestManager(t)
		defer closeLog()
		ctx := context.Background()
		work, _, err := m.CreateWorkUnit(ctx, "p", "k", 2, testGovernanceIntent("wu-foo"))
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := m.CreateRun(ctx, "p", "k", work.ID, 100, time.Hour, 2, testGovernanceIntent("run-foo"))
		if err != nil {
			t.Fatal(err)
		}
		req, err := m.BeginRequestAttributed(ctx, "p", "k", "req", "model", work.ID, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		a, err := m.ReserveLeaseDetailed(ctx, req, 100, LeaseSpec{Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: 43, PreparedInputTokens: 3, PreparedOutputTokens: 20, PriceSnapshot: testPriceSnapshot(t, domain.BillingModeMetered), TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, AttemptMetadata{DeploymentID: "dep_test"})
		if err != nil {
			t.Fatal(err)
		}
		if err = m.MarkStarted(ctx, a); err != nil {
			t.Fatal(err)
		}
		if stage == "premature" {
			if err = m.Finalize(ctx, req, "accounting_error"); err == nil {
				t.Fatal("finalized pending attempt")
			}
		}
		if stage == "legacy" {
			// Simulate an older writer that appended the final before settlement.
			final, err := m.finalizationEvent(req, "accounting_error")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = m.log.Append(ctx, final); err != nil {
				t.Fatal(err)
			}
			st = ledger.NewState()
			if _, err = m.log.Replay(ledger.Watermark{}, st.Apply); err != nil {
				t.Fatal(err)
			}
			m, err = New(m.log, st, m.periods)
			if err != nil {
				t.Fatal(err)
			}
		}
		err = m.RecoverPendingLeases(ctx)
		fresh := ledger.NewState()
		_, replay := m.log.Replay(ledger.Watermark{}, fresh.Apply)
		snap, snapErr := st.GovernanceSnapshot(ctx, ledger.GovernanceSnapshotOptions{ProjectID: "p", WorkUnitID: work.ID, IncludeCosts: true, IncludeRuns: true})
		t.Logf("stage=%s recovery=%v replay=%v pending=%d inflight=%v snapErr=%v", stage, err, replay, st.PendingReservations(), snap.InflightWorkUnit[work.ID], snapErr)
		if err != nil || replay != nil || snapErr != nil || st.PendingReservations() != 0 || snap.InflightWorkUnit[work.ID] {
			t.Error("recovery did not close cleanly")
		}
	}
}

func TestParallelSettlementAndFinalizationCommitOnlyOnce(t *testing.T) {
	m, live, closeLog := newTestManager(t)
	defer closeLog()
	ctx := t.Context()
	a, err := m.BeginAttempt(ctx, "p", 100, "req", 43)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.MarkStarted(ctx, a); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	var successes atomic.Int64
	for i := range 32 {
		group.Go(func() {
			s := Settlement{Outcome: "success", ProviderInputTokens: 10, ProviderOutputTokens: 5, CommittedMicrosUSD: 20}
			var err error
			if i%2 == 0 {
				err = m.Settle(ctx, a, s)
			} else {
				err = m.SettleAndFinalize(ctx, a, s, "success")
			}
			if err == nil {
				successes.Add(1)
			}
		})
	}
	group.Wait()
	if successes.Load() != 1 {
		t.Fatalf("successful settlements=%d", successes.Load())
	}
	if len(live.UnfinishedRequests()) > 0 {
		if err = m.FinalizeRequest(ctx, a, "success"); err != nil {
			t.Fatal(err)
		}
	}
	replay := ledger.NewState()
	wm, err := m.log.Replay(ledger.Watermark{}, replay.Apply)
	if err != nil || wm.Sequence != 5 || wm != live.Watermark() || replay.Balance("p", a.Period.ID, a.Period.TimezoneVersion).CommittedMicrosUSD != 20 {
		t.Fatalf("wm=%v err=%v", wm, err)
	}
}

func TestInterruptedRequestSurvivesSnapshotAndRecoveryIsIdempotent(t *testing.T) {
	m, live, closeLog := newTestManager(t)
	defer closeLog()
	ctx := t.Context()
	if _, err := m.BeginRequest(ctx, "p", "accepted"); err != nil {
		t.Fatal(err)
	}
	a, err := m.BeginAttempt(ctx, "p", 100, "started", 43)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.MarkStarted(ctx, a); err != nil {
		t.Fatal(err)
	}
	encoded, _, err := live.MarshalSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := ledger.UnmarshalStateSnapshot(encoded)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := New(m.log, restored, m.periods)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := recovered.RecoverPendingLeases(ctx); err != nil {
			t.Fatal(err)
		}
	}
	replay := ledger.NewState()
	wm, err := m.log.Replay(ledger.Watermark{}, replay.Apply)
	if err != nil || wm.Sequence != 7 || wm != restored.Watermark() || replay.PendingReservations() != 0 || len(replay.UnfinishedRequests()) != 0 || replay.Balance("p", a.Period.ID, a.Period.TimezoneVersion).CommittedMicrosUSD != 43 {
		t.Fatalf("wm=%v err=%v", wm, err)
	}
}

func TestOverflowRejectedBeforeAppendingSettlement(t *testing.T) {
	m, _, closeLog := newTestManager(t)
	defer closeLog()
	ctx := t.Context()
	var attempts []Attempt
	for _, id := range []string{"a", "b"} {
		a, err := m.BeginAttempt(ctx, "p", 0, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err = m.MarkStarted(ctx, a); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, a)
	}
	if err := m.Settle(ctx, attempts[0], Settlement{Outcome: "success", CommittedMicrosUSD: math.MaxInt64}); err != nil {
		t.Fatal(err)
	}
	before := m.log.Stats().Records
	if err := m.SettleAndFinalize(ctx, attempts[1], Settlement{Outcome: "success", CommittedMicrosUSD: 1}, "success"); err == nil || m.log.Stats().Records != before {
		t.Fatal("overflow entered WAL")
	}
	if _, err := m.log.Replay(ledger.Watermark{}, ledger.NewState().Apply); err != nil {
		t.Fatal(err)
	}
}

func TestTransitionLocksIsolateRequestsAndReleaseEntries(t *testing.T) {
	var locks transitionLocks
	var active atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 100 {
				release := locks.acquire("same")
				if active.Add(1) != 1 {
					t.Error("overlapping transitions on one identity")
				}
				active.Add(-1)
				release()
			}
		})
	}
	wg.Wait()
	if len(locks.active) != 0 {
		t.Fatal("inactive request identities retained")
	}
}
