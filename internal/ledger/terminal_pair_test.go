package ledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func terminalEvents() (Event, Event) {
	a := validReservation("settled", "attempt")
	a.Kind = EventAttemptSettled
	a.ReservationMicrosUSD = nil
	a.CommittedMicrosUSD = MicrosUSD(25)
	a.Outcome = "success"
	b := a
	b.EventID, b.Kind, b.AttemptID, b.CommittedMicrosUSD = "finished", EventRequestFinalized, "", nil
	return a, b
}

func TestTerminalPairTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.wal")
	opts := Options{MaxBatch: 2, ChainKey: testChainKey}
	l, err := OpenWithOptions(path, NewStatus(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a, b := terminalEvents()
	bad := b
	bad.ProjectID = "other"
	if _, _, err := l.AppendSettlementAndFinalization(t.Context(), a, bad); err == nil || l.Stats().Records != 0 {
		t.Fatal("mismatched pair was admitted")
	}
	if _, err := l.Append(t.Context(), validReservation("reserved", a.AttemptID)); err != nil {
		t.Fatal(err)
	}
	started := validReservation("started", a.AttemptID)
	started.Kind, started.ReservationMicrosUSD = EventAttemptStarted, nil
	startWM, err := l.Append(t.Context(), started)
	if err != nil {
		t.Fatal(err)
	}
	first, last, err := l.AppendSettlementAndFinalization(t.Context(), a, b)
	if err != nil || first.Sequence != 3 || last.Sequence != 4 || first.Offset >= last.Offset || l.Stats().Syncs != 3 {
		t.Fatalf("first=%v last=%v err=%v", first, last, err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	// Leave a complete settlement and an incomplete final frame. Recovery
	// must apply the charge once and have no pending lease to charge again.
	if err := os.Truncate(path, last.Offset-1); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenWithOptions(path, NewStatus(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	state := NewState()
	wm, err := reopened.Replay(Watermark{}, state.Apply)
	balance := state.Balance(a.ProjectID, a.PeriodID, a.PeriodTimezoneVersion)
	if balance.CommittedMicrosUSD != 25 || balance.ReservedMicrosUSD != 0 {
		t.Fatalf("recovered balance=%+v", balance)
	}
	if err != nil || wm != first || len(state.PendingLeases()) != 0 {
		t.Fatalf("recovered=%v err=%v", wm, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	// If the settlement itself is torn, the conservative recovery path
	// must still see the started attempt, with no charge applied yet.
	if err := os.Truncate(path, first.Offset-1); err != nil {
		t.Fatal(err)
	}
	prefix, err := OpenWithOptions(path, NewStatus(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer prefix.Close()
	state = NewState()
	wm, err = prefix.Replay(Watermark{}, state.Apply)
	pending := state.PendingLeases()
	balance = state.Balance(a.ProjectID, a.PeriodID, a.PeriodTimezoneVersion)
	if err != nil || wm != startWM || len(pending) != 1 || !pending[0].Started ||
		pending[0].Reservation.AttemptID != a.AttemptID || balance.CommittedMicrosUSD != 0 {
		t.Fatalf("recovered=%v pending=%+v balance=%+v err=%v", wm, pending, balance, err)
	}
}

func TestTerminalPairCarryPreservesFIFO(t *testing.T) {
	l := Log{options: Options{MaxBatch: 3}, appendQueue: make(chan appendRequest, 2)}
	single := func(kind EventKind) appendRequest {
		return appendRequest{kind: kind, result: make(chan appendResult, 1)}
	}
	pair := func() appendRequest {
		a, b := single(EventAttemptSettled), single(EventRequestFinalized)
		a.final = &b
		return a
	}
	first, second, third := pair(), pair(), single(EventRequestAccepted)
	l.appendQueue <- second
	l.appendQueue <- third
	scratch := make([]appendRequest, 3)
	batch, carry := l.collectBatch(scratch, first, batchHint{})
	if len(batch) != 2 || batch[0].result != first.result || batch[1].result != first.final.result || carry.result != second.result {
		t.Fatal("split or reordered first pair")
	}
	batch, carry = l.collectBatch(scratch, carry, batchHint{})
	if len(batch) != 3 || batch[0].result != second.result || batch[1].result != second.final.result || batch[2].result != third.result || carry.result != nil {
		t.Fatal("carried pair lost its place")
	}
}

func TestTerminalPairCancellationAndCloseAwaitSync(t *testing.T) {
	var d *snapshotBlockingDurability
	l, err := OpenWithOptions(filepath.Join(t.TempDir(), "usage.wal"), NewStatus(), Options{MaxBatch: 2, ChainKey: testChainKey, WrapDurability: func(file *os.File) DurabilityWriter {
		d = &snapshotBlockingDurability{file: file, entered: make(chan struct{}), release: make(chan struct{})}
		return d
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.block.Store(true)
	a, b := terminalEvents()
	done := make(chan error, 1)
	go func() { _, _, err := l.AppendSettlementAndFinalization(ctx, a, b); done <- err }()
	select {
	case <-d.entered:
	case err := <-done:
		t.Fatalf("returned before sync: %v", err)
	case <-time.After(5 * time.Second):
		close(d.release)
		t.Fatal("no sync")
	}
	cancel()
	closed := make(chan error, 1)
	go func() { closed <- l.Close() }()
	<-l.closeSignal
	select {
	case err := <-done:
		close(d.release)
		t.Fatalf("cancel released unconfirmed write: %v", err)
	default:
	}
	close(d.release)
	if err := errors.Join(<-done, <-closed); err != nil || l.Stats().Records != 2 {
		t.Fatalf("records=%d err=%v", l.Stats().Records, err)
	}
}

func TestFollowupHintOnlyShortensLinger(t *testing.T) {
	kind := []EventKind{EventRequestAccepted, EventReservationCreated, EventAttemptStarted, EventAttemptSettled, EventRequestFinalized}
	for i, k := range kind {
		prev := []appendRequest{{kind: k}, {kind: k}}
		hint := followupHint(prev)
		if i == len(kind)-1 {
			if hint.count != 0 {
				t.Fatal("a closed request predicted another wave")
			}
			break
		}
		if hint.count != 2 || hint.kind != kind[i+1] {
			t.Fatalf("hint=%+v after %v", hint, k)
		}
		prev[1].kind = kind[i+1]
		if followupHint(prev).count != 0 {
			t.Fatal("mixed wave retained a hint")
		}
	}
	l := Log{options: Options{MaxBatch: 4, FlushInterval: time.Second}, appendQueue: make(chan appendRequest, 4)}
	follow := appendRequest{kind: EventAttemptStarted}
	l.appendQueue <- follow
	extra := appendRequest{kind: EventRequestAccepted}
	l.appendQueue <- extra
	before := time.Now()
	batch, carry := l.collectBatch(make([]appendRequest, 4), follow, batchHint{follow.kind, 2})
	if len(batch) != 3 || batch[2].kind != extra.kind || carry.result != nil || time.Since(before) >= time.Second {
		t.Fatalf("follow-ups split or stalled: batch=%d elapsed=%s", len(batch), time.Since(before))
	}
}
