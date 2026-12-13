package usage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/ledger"
	bbolt "go.etcd.io/bbolt"
)

func historyRecord(n uint64, kind ledger.EventKind) ledger.Record {
	id := fmt.Sprintf("req_%06d", n)
	return ledger.Record{Generation: 1, Sequence: n, Offset: int64(n) * 100, Event: ledger.Event{
		EventID: "event_" + id, Kind: kind, RequestID: id,
		ProjectID: "project", PeriodID: "period",
		OccurredAt: time.Unix(1800000000, 0).UTC(), Outcome: "rejected",
	}}
}

func TestUsageErrorIncludesFallbackAndTerminalFailures(t *testing.T) {
	a := failureFixture(t)
	for _, tc := range []struct {
		status string
		count  int
	}{{"error", 3}, {"provider_error", 3}, {"success", 2}, {"", 5}, {"unknown", 0}} {
		page, err := a.QueryAttempts(AttemptQuery{Limit: 100, Status: tc.status})
		if err != nil || len(page.Attempts) != tc.count {
			t.Errorf("status %q returned %d, want %d: %v", tc.status, len(page.Attempts), tc.count, err)
		}
	}
}

func TestHistoryCleanReadsDoNotWrite(t *testing.T) {
	a := failureFixture(t)
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	before := a.History().WriteStats().Commits
	a, err := RestoreAggregate(a.History())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.QueryAttempts(AttemptQuery{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.QueryFailedRequests(FailureQuery{Limit: 1}); err != nil {
		t.Fatal(err)
	}
	if got := a.History().WriteStats().Commits; got != before {
		t.Errorf("clean reads wrote %d batches", got-before)
	}
	r := historyRecord(a.Watermark().Sequence+1, ledger.EventRequestAccepted)
	if err := a.Apply(r); err != nil {
		t.Fatal(err)
	}
	restored, err := restoreOneRound(a)
	if err != nil {
		t.Fatal(err)
	}
	if restored.activeCount() != 1 || restored.Watermark() != a.Watermark() {
		t.Fatal("pending-only change not retained")
	}
}

func TestFailedLookupChecksIndexAndCursor(t *testing.T) {
	a, successKey, _ := flushedFailureFixture(t)
	old := historyScanBudget
	historyScanBudget = 1
	defer func() { historyScanBudget = old }()
	q := FailureQuery{RequestID: "req_failed", Limit: 1, DeploymentID: "dep_a"}
	p, err := a.QueryFailedRequests(q)
	if err != nil || len(p.Failures) != 1 || p.NextCursor != "" {
		t.Fatalf("exact lookup was truncated: %+v %v", p, err)
	}
	q.BeforeSequence = p.Failures[0].Sequence
	if p, err := a.QueryFailedRequests(q); err != nil || len(p.Failures) != 0 || p.NextCursor != "" {
		t.Fatal("cursor boundary not exclusive")
	}
	q.BeforeSequence = 0
	q.ProviderID = "provider_b"
	if p, err := a.QueryFailedRequests(q); err != nil || len(p.Failures) != 0 {
		t.Fatal("joined filters across attempts")
	}
	if err := a.history.db.Update(func(tx *bbolt.Tx) error { return tx.Bucket(historyRequestIndex).Put([]byte(q.RequestID), successKey) }); err != nil {
		t.Fatal(err)
	}
	if _, err := a.QueryFailedRequests(q); !errors.Is(err, errHistoryRowTampered) {
		t.Fatalf("wrong request index accepted: %v", err)
	}
}

func TestHistoryOutOfOrderCompletion(t *testing.T) {
	a := newTestAggregate(t)
	start := historyRecord(1, ledger.EventRequestFinalized).Event.OccurredAt
	for n := uint64(1); n <= 4; n++ {
		r := historyRecord(n, ledger.EventRequestFinalized)
		if n%2 == 1 {
			r.Event.Kind = ledger.EventAttemptSettled
			r.Event.AttemptID = "att_" + r.Event.RequestID
			r.Event.CommittedMicrosUSD = ledger.MicrosUSD(1)
		}
		if n > 2 {
			r.Event.OccurredAt = start.Add(-2 * time.Hour)
		}
		if err := a.Apply(r); err != nil {
			t.Fatal(err)
		}
	}
	p, err := a.QueryAttempts(AttemptQuery{Start: start, Limit: 10})
	if err != nil || len(p.Attempts) != 1 {
		t.Errorf("attempts: %+v %v", p, err)
	}
	f, err := a.QueryFailedRequests(FailureQuery{Start: start, Limit: 10})
	if err != nil || len(f.Failures) != 1 {
		t.Errorf("failures: %+v %v", f, err)
	}
}

type replayFunc func(ledger.Watermark, func(ledger.Record) error) (ledger.Watermark, error)

func (f replayFunc) Replay(w ledger.Watermark, v func(ledger.Record) error) (ledger.Watermark, error) {
	return f(w, v)
}

func TestCollectorArrivalAfterReplaySnapshot(t *testing.T) {
	a := newTestAggregate(t)
	var c *Collector
	replay := replayFunc(func(w ledger.Watermark, visit func(ledger.Record) error) (ledger.Watermark, error) {
		if w.Sequence == 0 {
			if err := visit(historyRecord(1, ledger.EventRequestFinalized)); err != nil {
				return w, err
			}
			c.Observe(historyRecord(2, ledger.EventRequestFinalized))
		}
		return a.Watermark(), nil
	})
	c, _ = NewCollector(a, replay, 4)
	if err := c.CatchUp(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.Observe(historyRecord(3, ledger.EventRequestFinalized))
	c.drainLocked()
	if a.Totals().Requests != 3 || a.Watermark().Sequence != 3 {
		t.Fatalf("gap: requests=%d watermark=%d", a.Totals().Requests, a.Watermark().Sequence)
	}
}

func TestRejectedApplyLeavesNoPartialHistory(t *testing.T) {
	a := newTestAggregate(t)
	r := historyRecord(1, ledger.EventRequestAccepted)
	if err := a.Apply(r); err != nil {
		t.Fatal(err)
	}
	r.Event.Kind = ledger.EventAttemptSettled
	r.Event.AttemptID = "attempt"
	r.Event.EventID = "settle"
	r.Event.CommittedMicrosUSD = ledger.MicrosUSD(1)
	r.Sequence++
	r.Event.ProviderInputTokens = 1
	a.totals.InputTokens = math.MaxInt64
	if err := a.Apply(r); err == nil {
		t.Fatal("expected overflow")
	}
	if s, _ := a.activeRequest(r.Event.RequestID); s.Attempts != 0 || a.PendingRecords() != 0 || a.Totals().Attempts != 0 || len(a.hourly) != 0 {
		t.Errorf("partial update after overflow: attempts=%d pending=%d", s.Attempts, a.PendingRecords())
	}
	a.totals.InputTokens = 0
	if err := a.Apply(r); err != nil {
		t.Fatal(err)
	}
	if s, _ := a.activeRequest(r.Event.RequestID); s.Attempts != 1 || a.Totals().Attempts != 1 {
		t.Fatal("retry double counted")
	}
}

func BenchmarkUsageHistoryRead(b *testing.B) {
	a := newTestAggregate(b)
	for n := uint64(1); n <= 10000; n++ {
		if err := a.Apply(historyRecord(n, ledger.EventRequestFinalized)); err != nil {
			b.Fatal(err)
		}
		if err := a.FlushIfFull(); err != nil {
			b.Fatal(err)
		}
	}
	if err := a.Flush(); err != nil {
		b.Fatal(err)
	}
	for _, q := range []struct {
		name, id string
		count    int
	}{{"Oldest", "req_000001", 1}, {"Missing", "absent", 0}, {"LatestPage", "", 100}} {
		b.Run(q.name, func(b *testing.B) {
			for b.Loop() {
				page, err := a.QueryFailedRequests(FailureQuery{Limit: 100, RequestID: q.id})
				if err != nil || len(page.Failures) != q.count {
					b.Fatal(err, len(page.Failures))
				}
			}
		})
	}
	b.Run("IdleFlush", func(b *testing.B) {
		for b.Loop() {
			if err := a.Flush(); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkUsageReadBarrier(b *testing.B) {
	a := newTestAggregate(b)
	r := replayFunc(func(w ledger.Watermark, _ func(ledger.Record) error) (ledger.Watermark, error) { return w, nil })
	c, _ := NewCollector(a, r, 8)
	if err := a.Apply(historyRecord(1, ledger.EventRequestFinalized)); err != nil {
		b.Fatal(err)
	}
	if err := c.CatchUp(b.Context()); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if err := c.CatchUp(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}

func TestCleanFlushAuthenticatesCommittedState(t *testing.T) {
	a := failureFixture(t)
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := a.history.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket(historyMeta)
		raw := append([]byte(nil), b.Get(historyKeyState)...)
		raw[0] ^= 1
		return b.Put(historyKeyState, raw)
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Flush(); !errors.Is(err, errHistoryRowTampered) {
		t.Fatalf("clean flush missed altered state: %v", err)
	}
}

func TestCollectorDoesNotSkipLiveGap(t *testing.T) {
	a := newTestAggregate(t)
	replay := replayFunc(func(w ledger.Watermark, visit func(ledger.Record) error) (ledger.Watermark, error) {
		for n := w.Sequence + 1; n <= 3; n++ {
			if err := visit(historyRecord(n, ledger.EventRequestFinalized)); err != nil {
				return w, err
			}
		}
		return w, nil
	})
	c, _ := NewCollector(a, replay, 4)
	c.lagging.Store(false)
	c.Observe(historyRecord(1, ledger.EventRequestFinalized))
	c.Observe(historyRecord(3, ledger.EventRequestFinalized))
	c.drainLocked()
	if !c.Stats().Lagging || a.Watermark().Sequence != 1 {
		t.Fatal("live gap was crossed")
	}
	if err := c.CatchUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a.Totals().Requests != 3 || c.Stats().Lagging {
		t.Fatal("authoritative replay did not repair gap")
	}
}

func TestResourceCompletionRollupErrorIsAtomic(t *testing.T) {
	a := newTestAggregate(t)
	r := historyRecord(1, ledger.EventAttemptSettled)
	r.Event.ProviderResourceID = "job"
	r.Event.CompleteResourceRequest = true
	r.Event.AttemptID = "att"
	r.Event.CommittedMicrosUSD = ledger.MicrosUSD(1)
	r.Event.Outcome = "success"
	if err := r.Event.Validate(); err != nil {
		t.Fatal(err)
	}
	project := rollupDimensions(r.Event, false)[1]
	row := requestRollup(r.Event, 1, 0, false)
	a.rollupDelta[project] = &row
	a.rollupDelta[project].Requests = math.MaxInt64
	if err := a.Apply(r); err == nil {
		t.Fatal("expected request rollup overflow")
	}
	if len(a.rollupDelta) != 1 || a.rollupDelta[project].Attempts != 0 || a.PendingRecords() != 0 || a.activeCount() != 0 || a.Metrics() != (Metrics{}) || a.Totals() != (Bucket{}) {
		t.Fatal("partial attempt survived rejected finalization")
	}
}

// Compare both real bbolt walks with a direct descending filter, including
// empty pages, lookahead at the budget boundary and a non-monotonic clock.
func TestHistoryPaginationMatchesEveryFiveRowPattern(t *testing.T) {
	old := historyScanBudget
	defer func() { historyScanBudget = old }()
	for mask := 0; mask < 32; mask++ {
		a := newTestAggregate(t)
		start := historyRecord(1, ledger.EventAttemptSettled).Event.OccurredAt
		var want []uint64
		for n := uint64(1); n <= 5; n++ {
			r := historyRecord(n, ledger.EventAttemptSettled)
			r.Event.AttemptID = "att_" + r.Event.RequestID
			r.Event.ProviderResourceID = "job_" + r.Event.RequestID
			r.Event.CompleteResourceRequest = true
			r.Event.CommittedMicrosUSD = ledger.MicrosUSD(1)
			if mask&(1<<(n-1)) == 0 {
				r.Event.OccurredAt = start.Add(-2 * time.Hour)
			} else {
				want = append(want, n)
			}
			if err := a.Apply(r); err != nil {
				t.Fatal(err)
			}
		}
		slices.Reverse(want)
		for budget := 1; budget <= 6; budget++ {
			historyScanBudget = budget
			for limit := 1; limit <= 5; limit++ {
				for _, failed := range []bool{false, true} {
					var got []uint64
					var before uint64
					for {
						var cursor string
						if failed {
							page, err := a.QueryFailedRequests(FailureQuery{Limit: limit, Start: start, BeforeSequence: before})
							if err != nil {
								t.Fatal(err)
							}
							for _, v := range page.Failures {
								got = append(got, v.Sequence)
							}
							cursor = page.NextCursor
						} else {
							page, err := a.QueryAttempts(AttemptQuery{Limit: limit, Start: start, BeforeSequence: before})
							if err != nil {
								t.Fatal(err)
							}
							for _, v := range page.Attempts {
								got = append(got, v.Sequence)
							}
							cursor = page.NextCursor
						}
						if cursor == "" {
							break
						}
						next, err := DecodeCursor(cursor)
						if err != nil || next == 0 || before != 0 && next >= before {
							t.Fatalf("invalid progress %d -> %q", before, cursor)
						}
						before = next
					}
					if !slices.Equal(got, want) {
						t.Fatalf("mask=%05b budget=%d limit=%d failed=%t got %v want %v", mask, budget, limit, failed, got, want)
					}
				}
			}
		}
	}
}
