package usage

import (
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/ledger"
	bbolt "go.etcd.io/bbolt"
)

// The query flushes settlement 2. Hold the bbolt writer until the batch has
// detached, then let the live collector apply finalization 3 before the
// query can read. Only the next query flushes 3.
func TestUsageQueryWhileFinalizing(t *testing.T) {
	for _, query := range []string{"detail", "dashboard"} {
		t.Run(query, func(t *testing.T) {
			a := newTestAggregate(t)
			accepted := historyRecord(1, ledger.EventRequestAccepted)
			id, at := accepted.Event.RequestID, accepted.Event.OccurredAt
			settled := historyRecord(2, ledger.EventAttemptSettled)
			settled.Event.RequestID = id
			settled.Event.AttemptID = "attempt"
			settled.Event.Outcome = "success"
			settled.Event.CommittedMicrosUSD = ledger.MicrosUSD(7)
			final := historyRecord(3, ledger.EventRequestFinalized)
			final.Event.RequestID, final.Event.Outcome = id, "success"
			if err := a.Apply(accepted); err != nil {
				t.Fatal(err)
			}
			if err := a.Flush(); err != nil {
				t.Fatal(err)
			}
			if err := a.Apply(settled); err != nil {
				t.Fatal(err)
			}
			if a.PendingRecords() != 1 {
				t.Fatal("expected an unflushed settlement")
			}

			var detail RequestDetail
			var found bool
			var dashboard Dashboard
			var readErr error
			var done chan struct{}
			err := a.history.db.Update(func(*bbolt.Tx) error {
				done = make(chan struct{})
				go func() {
					defer close(done)
					if query == "detail" {
						detail, found, readErr = a.RequestDetail(id)
					} else {
						dashboard, readErr = a.Dashboard(at, stampedDay())
					}
				}()
				timeout := time.After(5 * time.Second)
				for a.PendingRecords() != 0 {
					select {
					case <-done:
						return errors.New("query returned before flushing")
					case <-timeout:
						return errors.New("query did not take the pending batch")
					default:
						runtime.Gosched()
					}
				}
				return a.Apply(final)
			})
			if done != nil {
				<-done
			}
			if err != nil {
				t.Fatal(err)
			}
			if readErr != nil {
				t.Fatal(readErr)
			}
			if s := a.HistoryStats(); s.Applied.Sequence != 3 || s.Committed.Sequence != 2 {
				t.Fatalf("unexpected query boundary: %+v", s)
			}
			if query == "detail" {
				if !found || detail.Summary.RequestID != id || detail.Summary.Sequence != 0 || detail.Summary.Outcome != "" ||
					detail.Summary.Attempts != 1 || detail.Summary.CostMicrosUSD != 7 || len(detail.Attempts) != 1 || detail.Attempts[0].Sequence != 2 {
					t.Fatalf("missing or inconsistent in-flight detail: found=%t detail=%+v", found, detail)
				}
				detail, found = detailOf(t, a, id)
				if !found || detail.Summary.Sequence != 3 || detail.Summary.Outcome != "success" || len(detail.Attempts) != 1 {
					t.Fatalf("missing finalized detail: found=%t detail=%+v", found, detail)
				}
			} else {
				if dashboard.Watermark != 2 || dashboard.Active != 1 || dashboard.Today.Requests != 0 || dashboard.Today.Attempts != 1 ||
					dashboard.Today.CostMicrosUSD != 7 || len(dashboard.Hourly) != 1 || dashboard.Hourly[0].Requests != 0 {
					t.Fatalf("inconsistent in-flight dashboard: %+v", dashboard)
				}
				dashboard = dashboardOf(t, a, at, stampedDay())
				if dashboard.Watermark != 3 || dashboard.Active != 0 || dashboard.Today.Requests != 1 || dashboard.Today.Attempts != 1 {
					t.Fatalf("inconsistent finalized dashboard: %+v", dashboard)
				}
			}
		})
	}
}

func TestPendingRequestSnapshotSurvivesRestoreAndAuthenticatesRows(t *testing.T) {
	a := newTestAggregate(t)
	accepted := historyRecord(1, ledger.EventRequestAccepted)
	if err := a.Apply(accepted); err != nil {
		t.Fatal(err)
	}
	a, err := restoreOneRound(a)
	if err != nil {
		t.Fatal(err)
	}
	id := accepted.Event.RequestID
	before := a.History().WriteStats().Commits
	if detail, found := detailOf(t, a, id); !found || detail.Summary.Sequence != 0 || detail.Summary.RequestID != id || len(detail.Attempts) != 0 {
		t.Fatalf("missing accepted request: %+v", detail)
	}
	if _, found := detailOf(t, a, "missing"); found {
		t.Fatal("invented an unknown request")
	}
	if d := dashboardOf(t, a, accepted.Event.OccurredAt, stampedDay()); d.Active != 1 || d.Watermark != 1 || d.Today.Requests != 0 {
		t.Fatalf("invalid pending-only dashboard: %+v", d)
	}
	if got := a.History().WriteStats().Commits; got != before {
		t.Fatal("clean snapshot reads rewrote history")
	}
	if err := a.history.db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket(historyPendingRequests).Put([]byte(id), []byte("damaged"))
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.RequestDetail(id); !errors.Is(err, errHistoryRowTampered) {
		t.Fatalf("pending row not authenticated: %v", err)
	}
}
