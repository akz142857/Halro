package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/semantic"
)

func terminalEmbedding(t *testing.T, f fixture) (openaiapi.EmbeddingResponse, error) {
	t.Helper()
	return f.service.Embeddings(t.Context(), f.plaintext, openaiapi.EmbeddingRequest{Model: "chat", Input: json.RawMessage(`["hello"]`)})
}

func TestUnaryTerminalAccounting(t *testing.T) {
	for _, tc := range []struct {
		name      string
		max       int
		ha        bool
		syncs     uint64
		embedding bool
	}{
		{"balanced", 8, false, 5, false}, {"strict", 1, false, 5, false}, {"replicated", 8, true, 5, false},
		{"embedding", 8, false, 4, true}, {"embedding-strict", 1, false, 5, true}, {"embedding-replicated", 8, true, 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := ledger.Options{MaxBatch: tc.max, FlushInterval: time.Millisecond}
			var waits []uint64
			if tc.ha {
				opts.AfterDurable = func(b ledger.DurableBatch) (uint64, error) { return b.LastSequence, nil }
				opts.WaitConfirmed = func(_ context.Context, i uint64) error { waits = append(waits, i); return nil }
			}
			f := newFixtureWithLedgerOptions(t, 1_000_000, opts)
			defer f.close()
			var err error
			if tc.embedding {
				_, err = terminalEmbedding(t, f)
			} else {
				_, err = f.service.Chat(t.Context(), f.plaintext, chatRequest())
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.ha && !slices.Equal(waits, []uint64{2, 3}) {
				t.Fatalf("confirmed %v", waits)
			}
			stats := f.log.Stats()
			if stats.Records != 5 || stats.Syncs != tc.syncs {
				t.Fatalf("records=%d syncs=%d, want 5 and %d", stats.Records, stats.Syncs, tc.syncs)
			}
			checkUnaryReplay(t, f, "success")
		})
	}
}

func checkUnaryReplay(t *testing.T, f fixture, outcome string) {
	t.Helper()
	var kinds []ledger.EventKind
	replay := ledger.NewState()
	wm, err := f.log.Replay(ledger.Watermark{}, func(r ledger.Record) error {
		kinds = append(kinds, r.Event.Kind)
		if r.Event.Kind == ledger.EventRequestFinalized && r.Event.Outcome != outcome {
			t.Errorf("final outcome=%q want %q", r.Event.Outcome, outcome)
		}
		return replay.Apply(r)
	})
	if err != nil || wm != f.state.Watermark() || wm != replay.Watermark() || len(replay.PendingLeases()) != 0 || !slices.Equal(kinds, []ledger.EventKind{ledger.EventRequestAccepted, ledger.EventReservationCreated, ledger.EventAttemptStarted, ledger.EventAttemptSettled, ledger.EventRequestFinalized}) {
		t.Fatalf("kinds=%v replay=%+v live=%+v err=%v", kinds, wm, f.state.Watermark(), err)
	}
}

func TestUnaryTerminalWriteFailure(t *testing.T) {
	f := newFixtureWithLedgerOptions(t, 1_000_000, ledger.Options{MaxBatch: 8, WrapDurability: func(file *os.File) ledger.DurabilityWriter { return &deferredFaultDurability{file: file, healthy: 3} }})
	defer f.close()
	if _, err := f.service.Chat(t.Context(), f.plaintext, chatRequest()); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("got %v", err)
	}
	if f.status.Load() != ledger.AccountingUnavailable || f.adapter.calls != 1 || f.state.Watermark().Sequence != 3 {
		t.Fatalf("status=%v calls=%d wm=%v", f.status.Load(), f.adapter.calls, f.state.Watermark())
	}
}

type lostTerminalAck struct {
	*os.File
	syncs  int
	failAt int
}

func (d *lostTerminalAck) Sync() error {
	if err := d.File.Sync(); err != nil {
		return err
	}
	d.syncs++
	if d.syncs == d.failAt {
		return syscall.EIO
	}
	return nil
}

// The storage device can persist both frames and still report an error.
// The caller must fail closed, without retrying upstream or appending a
// second finalization. Reopening must find exactly one charge.
func TestUnaryTerminalSyncUncertain(t *testing.T) {
	for _, tc := range []struct {
		name       string
		embedding  bool
		failAt     int
		wantCharge int64
		wantFinals int
	}{
		{"paired embedding", true, 4, 4, 1},
		{"chat settlement", false, 4, 20, 0},
		{"chat finalization", false, 5, 20, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {

			var path string
			f := newFixtureWithLedgerOptions(t, 1_000_000, ledger.Options{
				MaxBatch: 8, WrapDurability: func(file *os.File) ledger.DurabilityWriter {
					path = file.Name()
					return &lostTerminalAck{File: file, failAt: tc.failAt}
				},
			})
			defer f.close()
			var err error
			var model string
			if tc.embedding {
				response, callErr := terminalEmbedding(t, f)
				model, err = response.Model, callErr
			} else {
				response, callErr := f.service.Chat(t.Context(), f.plaintext, chatRequest())
				model, err = response.Model, callErr
			}
			if !errors.Is(err, syscall.EIO) || model != "" || f.adapter.calls != 1 ||
				f.status.Load() != ledger.AccountingUnavailable || f.state.Watermark().Sequence != uint64(tc.failAt-1) {
				t.Fatalf("response=%q calls=%d status=%v wm=%v err=%v", model, f.adapter.calls, f.status.Load(), f.state.Watermark(), err)
			}
			f.close()
			log, err := ledger.OpenWithOptions(path, ledger.NewStatus(), ledger.Options{ChainKey: testChainKey})
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			state := ledger.NewState()
			var charges, finals int
			wm, err := log.Replay(ledger.Watermark{}, func(record ledger.Record) error {
				switch e := record.Event; e.Kind {
				case ledger.EventAttemptSettled:
					charges++
					if e.CommittedMicrosUSD == nil || *e.CommittedMicrosUSD != tc.wantCharge || e.TokenEstimated {
						t.Errorf("unexpected charge %+v", e)
					}
				case ledger.EventRequestFinalized:
					finals++
				}
				return state.Apply(record)
			})
			if err != nil || wm.Sequence != uint64(4+tc.wantFinals) || charges != 1 || finals != tc.wantFinals || len(state.PendingLeases()) != 0 {
				t.Fatalf("replay=%v charges=%d finals=%d pending=%d err=%v", wm, charges, finals, len(state.PendingLeases()), err)
			}
		})
	}
}

func TestUnaryRenderFailureStillSettles(t *testing.T) {
	f := newFixture(t, 1_000_000)
	defer f.close()
	if err := f.service.chatWithRender(t.Context(), f.plaintext, chatRequest(), func(semantic.GenerateResult) error { return errors.New("broken renderer") }); err == nil {
		t.Fatal("render succeeded")
	}
	checkUnaryReplay(t, f, "provider_error")
}

func TestUnaryRenderPanicStillSettles(t *testing.T) {
	f := newFixture(t, 1_000_000)
	defer f.close()
	func() {
		defer func() {
			if recover() != "renderer panic" {
				t.Fatal("did not propagate renderer panic")
			}
		}()
		_ = f.service.chatWithRender(t.Context(), f.plaintext, chatRequest(), func(semantic.GenerateResult) error { panic("renderer panic") })
	}()
	checkUnaryReplay(t, f, "rejected")
}

func TestUnaryChargeDurableBeforeRender(t *testing.T) {
	f := newDeferredFixture(t)
	ctx := keyed("crash-while-rendering")
	func() {
		defer func() {
			if recover() != "renderer stopped" {
				t.Fatal("lost renderer panic")
			}
		}()
		_ = f.service.chatWithRender(ctx, f.plaintext, chatRequest(), func(semantic.GenerateResult) error {
			state := ledger.NewState()
			wm, err := f.log.Replay(ledger.Watermark{}, func(r ledger.Record) error {
				if r.Sequence == 4 && (r.Event.Kind != ledger.EventAttemptSettled || r.Event.CommittedMicrosUSD == nil || *r.Event.CommittedMicrosUSD != 20) {
					t.Error("actual charge not retained")
				}
				return state.Apply(r)
			})
			if err != nil || wm.Sequence != 4 || len(state.PendingLeases()) != 0 {
				t.Errorf("at render: sequence=%d pending=%d err=%v", wm.Sequence, len(state.PendingLeases()), err)
			}
			panic("renderer stopped")
		})
	}()
	checkUnaryReplay(t, f.fixture, "rejected")
	rows := f.store.all()
	if len(rows) != 1 || rows[0].CreationStatus != creationUnknown {
		t.Error("interrupted response reported as delivered")
	}
}
