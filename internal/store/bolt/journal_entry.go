package bolt

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/akz142857/Halro/internal/metadatajournal"
	bbolt "go.etcd.io/bbolt"
)

// view runs a read-only transaction. It records nothing and exists so that a
// helper shared between a read and a write path has one signature.
func (s *Store) view(fn func(*Tx) error) error {
	return s.db.View(func(tx *bbolt.Tx) error { return fn(&Tx{tx: tx}) })
}

// update is the transaction entry of §6.1.2. Every authoritative write in this
// package goes through it, including the ones the offline CLI makes.
//
//	Begin(true)
//	→ the callback writes through the recorder
//	→ journal frame appended and fsynced
//	→ applied_journal_sequence put in the same transaction
//	→ Commit()
//
// The order is the whole design. bbolt has only a post-commit hook, so the
// entry holds the transaction itself rather than borrowing db.Update: the frame
// has to be durable before the commit, so that the journal is level with the
// projection or ahead of it and never behind. A crash between the fsync and the
// commit leaves a frame describing work the database has not done, which
// open-time reconciliation replays; the reverse would leave a committed write
// that no log describes, which nothing could recover.
func (s *Store) update(fn func(*Tx) error) error {
	return s.updateContext(context.Background(), fn)
}

// MetadataConfirmationError means the local transaction committed before the
// caller lost confirmation from the replication group.
type MetadataConfirmationError struct{ Cause error }

func (e *MetadataConfirmationError) Error() string                  { return e.Cause.Error() }
func (e *MetadataConfirmationError) Unwrap() error                  { return e.Cause }
func (e *MetadataConfirmationError) MetadataLocallyCommitted() bool { return true }

func (s *Store) updateContext(ctx context.Context, fn func(*Tx) error) error {
	receipt, requiresConfirmation, err := s.updateAll([]func(*Tx) error{fn})
	if err != nil || !requiresConfirmation {
		return err
	}
	if err := s.waitJournalConfirmed(ctx, receipt); err != nil {
		return &MetadataConfirmationError{Cause: err}
	}
	return nil
}

// updateAll runs several callbacks in one transaction and one frame. It is the
// merge layer that replaces db.Batch — see batch below for why db.Batch could
// not be kept.
func (s *Store) updateAll(callbacks []func(*Tx) error) (metadatajournal.AppendReceipt, bool, error) {
	if len(callbacks) == 0 {
		return metadatajournal.AppendReceipt{}, false, nil
	}
	s.journalMu.RLock()
	defer s.journalMu.RUnlock()
	tx, err := s.db.Begin(true)
	if err != nil {
		return metadatajournal.AppendReceipt{}, false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	recorder := newRecorder()
	wrapped := &Tx{tx: tx, recorder: recorder}
	for _, callback := range callbacks {
		if err := callback(wrapped); err != nil {
			return metadatajournal.AppendReceipt{}, false, err
		}
	}
	if err := recorder.finish(); err != nil {
		return metadatajournal.AppendReceipt{}, false, err
	}
	// A lookup that found nothing to clean up, or a batch of only losing
	// claims, has no changes to publish. Let the deferred rollback release
	// the writer without rewriting bbolt's freelist and meta page. Derived
	// and node-local writes have no journal operations but still need Commit.
	if len(recorder.ops) == 0 && len(recorder.local) == 0 {
		return metadatajournal.AppendReceipt{}, false, nil
	}
	if s.replica && len(recorder.replicated) > 0 {
		return metadatajournal.AppendReceipt{}, false, errors.New("replica metadata projection refuses authoritative local update")
	}
	var receipt metadatajournal.AppendReceipt
	if len(recorder.ops) > 0 && !s.publishing && !s.replica {
		if s.journal == nil {
			return metadatajournal.AppendReceipt{}, false, fmt.Errorf("%w: refusing a metadata write that nothing would record", ErrJournalUnavailable)
		}
		// Commit can fail after a durable append without terminating the
		// process. Under the bbolt writer and journalMu, this is the last
		// applied prefix and no other primary writer can advance the head.
		// Never let a later frame hide an unapplied one from startup replay.
		meta := wrapped.Bucket(bucketMeta)
		pos, err := readJournalPosition(meta)
		if err != nil {
			return metadatajournal.AppendReceipt{}, false, err
		}
		head := s.journal.Head()
		if !pos.present || pos.epoch != head.Epoch || pos.sequence != head.Sequence {
			return metadatajournal.AppendReceipt{}, false, fmt.Errorf("%w: projection %d/%d, journal %d/%d; reopen to reconcile before writing", ErrJournalDiverged, pos.epoch, pos.sequence, head.Epoch, head.Sequence)
		}
		var appendErr error
		receipt, appendErr = s.journal.AppendWithReceipt(recorder.ops)
		if appendErr != nil {
			return metadatajournal.AppendReceipt{}, false, fmt.Errorf("record metadata transaction: %w", appendErr)
		}
		// Written on the raw transaction rather than through the recorder: a
		// frame that recorded the sequence it had just been assigned would be
		// describing itself, and a Replica applying it would overwrite its own
		// position with the Primary's.
		if err := meta.bucket.Put(keyAppliedJournalSequence, encodeUint64(receipt.Record.Sequence)); err != nil {
			return metadatajournal.AppendReceipt{}, false, err
		}
	}
	id := int64(tx.ID())
	if err := tx.Commit(); err != nil {
		return metadatajournal.AppendReceipt{}, false, err
	}
	committed = true
	s.deferredQueue.advance(id, recorder.ops)
	return receipt, recorder.requiresConfirmation, nil
}

// migrate runs a writable transaction that is deliberately not recorded.
//
// Schema creation and migration rewrite the projection as a whole rather than
// operating on it, so they are published as a new journal epoch — the database
// they leave behind *is* the epoch's starting state. Recording them instead
// would mean a Replica replaying DDL, which is the thing physical replication
// was chosen to avoid.
func (s *Store) migrate(fn func(*Tx) error) error {
	return s.db.Update(func(tx *bbolt.Tx) error { return fn(&Tx{tx: tx}) })
}

func encodeUint64(value uint64) []byte {
	encoded := make([]byte, 8)
	binary.BigEndian.PutUint64(encoded, value)
	return encoded
}

func decodeUint64(encoded []byte) (uint64, bool) {
	if len(encoded) != 8 {
		return 0, false
	}
	return binary.BigEndian.Uint64(encoded), true
}

// batchState is the merge layer that replaces db.Batch.
//
// db.Batch could not be kept. It calls db.Update internally, may run a callback
// more than once, and has no point between "the callbacks have run" and "the
// transaction commits" — which is exactly where the frame has to be written. So
// the coalescing is rebuilt above the entry. One writer takes a bounded
// prefix of the queue per transaction. The replicated writes in each
// successful group share one frame and one journal sync.
//
// ADR 0012's three preconditions for a re-run callback are unchanged and still
// load-bearing here: the expected outcome must not be returned as an error,
// captured variables must be reset on each entry, and the callback must be
// idempotent. What changes is only who re-runs it.
type batchState struct {
	mu sync.Mutex
	// commit is the commit turn: one runBatch at a time takes the queue and
	// commits it (see runBatch).
	commit   sync.Mutex
	pending  []*batchCall
	timer    *time.Timer
	draining bool
	// Remember the number of callers drained without going idle (capped
	// at size) and the duration of the most recent commit.
	lastSize   int
	lastCost   time.Duration
	replicated bool
	// Per-store tunables let BenchmarkMetadataBatchDelay sweep the base
	// delay. A single writer normally waits this long. Concurrent groups
	// can wait longer (see window), or start immediately at the size cap.
	delay time.Duration
	size  int
}

type batchOutcome struct {
	err     error
	receipt metadatajournal.AppendReceipt
	confirm bool
}

type batchCall struct {
	fn      func(*Tx) error
	done    chan batchOutcome
	confirm bool
}

// batch waits for the callback's outcome. Read-only batches need no commit.
//
// A failing callback is dropped and its siblings are re-run in a fresh
// transaction, so one caller's error cannot fail another's write — the property
// db.Batch had and TestPricePinPreparationSurvivesBatchSiblingFailures pins. A
// failed attempt's operations never reach the journal, because the frame is
// written after every surviving callback has run.
func (s *Store) batch(fn func(*Tx) error) error {
	return s.enqueueBatch(context.Background(), fn, batchFollowup)
}

// A single budget decision can reject an entire wave of attempts. Group
// their cleanup writes just like the reservations that preceded them. A
// lone cleanup (including a lookup of an absent pin) need not wait for a
// timer, and replicated writes retain independent confirmation boundaries.
// Queue history is only a scheduling hint. All guards run inside the writer.
func (s *Store) cleanupMetadata(ctx context.Context, fn func(*Tx) error) error {
	q := &s.batches
	q.mu.Lock()
	busy := q.lastSize > 1 || q.draining || len(q.pending) > 0
	q.mu.Unlock()
	if busy && s.canBatchMetadataWrite() {
		return s.batch(fn)
	}
	return s.updateContext(ctx, fn)
}

type batchPhase uint8

const (
	batchFollowup batchPhase = iota
	batchClaim
	batchCompletion
)

func (s *Store) enqueueBatch(ctx context.Context, fn func(*Tx) error, phase batchPhase) error {
	s.batchCalls.Add(1)
	call := &batchCall{fn: fn, done: make(chan batchOutcome, 1)}
	q := &s.batches
	q.mu.Lock()
	q.pending = append(q.pending, call)
	if !q.draining {
		n := len(q.pending)
		window := q.window(n, phase)
		switch {
		case q.ready(n, phase == batchClaim):
			// Only one writer owns the next turn, even if the timer fired
			// just before the last slot was filled.
			if q.timer == nil || q.timer.Stop() {
				q.draining = true
				q.timer = nil
				go s.runBatch()
			}
		case n == 1:
			q.timer = time.AfterFunc(window, s.runBatch)
		case q.timer != nil && window > q.delay:
			// At most one extension per group. An already-running timer
			// owns the turn and cannot be reset.
			if q.timer.Stop() {
				q.timer.Reset(window)
			}
		}
	}
	q.mu.Unlock()
	return s.finishBatchOutcome(ctx, <-call.done)
}

func (s *Store) finishBatchOutcome(ctx context.Context, out batchOutcome) error {
	if out.err != nil {
		return out.err
	}
	if out.confirm {
		if err := s.waitJournalConfirmed(ctx, out.receipt); err != nil {
			return &MetadataConfirmationError{Cause: err}
		}
	}
	return nil
}

// runBatch commits whatever has queued, at most size callers per transaction,
// until the queue is empty.
//
// It takes the queue only once it holds the commit turn. Taking it first and
// then waiting for bbolt's writer lock — what db.Batch does — lets several
// small batches line up behind a busy writer, where they can never merge:
// each one, once committed, releases its callers together and they queue as a
// batch of the same size again, while a group whose arrivals spread past the
// delay splits in two. Under contention the batches only shrink, and every one
// of them pays a frame's fsync and a commit's. Measured on Linux at 64 workers
// (BenchmarkDeploymentPricePinCeiling), a three-second run fell to batches of
// seven and a quarter of its throughput. Holding the turn first means
// everything that arrived while the previous transaction committed goes into
// the next one.
func (s *Store) runBatch() {
	q := &s.batches
	q.commit.Lock()
	defer q.commit.Unlock()
	q.mu.Lock()
	q.timer = nil
	q.draining = true
	drained := 0
	for len(q.pending) != 0 {
		n := min(len(q.pending), q.size)
		// Transfer ownership of this prefix. The full slice expression
		// prevents a retry from appending into the still-queued tail.
		queued := q.pending[:n:n]
		q.pending = q.pending[n:]
		if len(q.pending) == 0 {
			q.pending = nil
		}
		q.mu.Unlock()
		start := time.Now()
		s.commitBatch(queued)
		clear(queued)
		elapsed := time.Since(start)
		q.mu.Lock()
		// A short tail can be part of a large wave. Remembering only
		// that tail can split the next wave at the base delay.
		drained = min(q.size, drained+n)
		q.lastSize, q.lastCost = drained, elapsed
	}
	q.draining = false
	q.mu.Unlock()
}

const largeGroup = 16

// A follow-up phase often reunites callers from the previous drain.
// Start as soon as that many arrive, without shrinking the actual batch
// limit. New claims may be a larger wave on independent HTTP connections.
func (q *batchState) ready(n int, newClaim bool) bool {
	return n >= q.size || (!newClaim && n >= largeGroup && n == q.lastSize)
}

// window returns the initial delay or a single opportunity to extend it.
// A large group is likely to return after a ledger sync. A cold queue needs
// a second arrival as evidence, and a steady small group must actually grow.
// Initial inference claims arrive across HTTP connections, while later
// stages wake together from a ledger commit. Splitting the first group can
// duplicate every subsequent sync. Bound the wait by measured commit cost
// and a hard cap per stage (docs/review/261213/storage-performance.md).
func (q *batchState) window(n int, phase batchPhase) time.Duration {
	trigger := largeGroup
	if q.lastSize >= largeGroup {
		trigger = 1
	} else if q.lastSize <= 1 {
		trigger = 2
	}
	if n != trigger {
		return q.delay
	}
	ceiling, allowance := 4*time.Millisecond, q.lastCost/4
	switch {
	case (q.replicated || phase == batchCompletion) && q.lastSize >= largeGroup:
		// Fragmenting a returning group also splits the next WAL and
		// quorum waits. Allow up to one measured commit, bounded as
		// for completions. A complete group still starts immediately.
		ceiling, allowance = 12*time.Millisecond, q.lastCost
	case phase == batchClaim:
		ceiling, allowance = 9*time.Millisecond, q.lastCost/2
	}
	if q.lastSize == 0 {
		return max(q.delay, ceiling)
	}
	return max(q.delay, min(ceiling, allowance))
}

// commitBatch runs the queue, and on a callback error drops that caller and
// retries the survivors.
//
// The retry is bounded by the queue length rather than by an attempt count:
// each pass either commits or removes exactly one caller, so a queue of n
// callers costs at most n transactions even when every one of them fails.
func (s *Store) commitBatch(queued []*batchCall) {
	for len(queued) > 0 {
		failedIndex := -1
		callbacks := make([]func(*Tx) error, len(queued))
		for index, call := range queued {
			index, call := index, call
			callbacks[index] = func(tx *Tx) error {
				// Share a physical journal frame while keeping each caller's
				// confirmation requirement and cancellation independent.
				// Recompute these bits on every transaction retry.
				previous := tx.recorder.requiresConfirmation
				tx.recorder.requiresConfirmation = false
				err := call.fn(tx)
				call.confirm = tx.recorder.requiresConfirmation
				tx.recorder.requiresConfirmation = previous || call.confirm
				if err == nil {
					// Attribute a swallowed recorder failure to this callback
					// so unrelated callers still retry on a clean transaction.
					err = tx.recorder.err
				}
				if err != nil {
					failedIndex = index
					return err
				}
				return nil
			}
		}
		receipt, requiresConfirmation, err := s.updateAll(callbacks)
		if err == nil {
			s.batchTransactions.Add(1)
			// Return confirmation receipts to callers before releasing the
			// batch commit turn so HA network confirmation waits never stall
			// subsequent metadata batches behind s.batches.commit.
			for _, call := range queued {
				call.done <- batchOutcome{receipt: receipt, confirm: requiresConfirmation && call.confirm}
			}
			return
		}
		if failedIndex < 0 {
			// The transaction itself failed — the journal append, the commit,
			// or the mixed-write check. That is nobody's callback in
			// particular, so everyone in the batch hears about it rather than
			// one caller being blamed for it.
			s.batchTransactions.Add(1)
			outcome := batchOutcome{err: err}
			for _, call := range queued {
				call.done <- outcome
			}
			return
		}
		s.batchRetries.Add(1)
		queued[failedIndex].done <- batchOutcome{err: err}
		queued = append(queued[:failedIndex], queued[failedIndex+1:]...)
	}
}

// flushBatches runs anything still queued. Close calls it so a caller blocked
// on the batch delay is not left waiting on a store that is going away.
func (s *Store) flushBatches() {
	s.batches.mu.Lock()
	timer := s.batches.timer
	s.batches.timer = nil
	s.batches.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	s.runBatch()
}

// attachedJournal is what a Store holds once its key is available.
type attachedJournal = metadatajournal.Log

// viewRaw and publishInto wrap a database this Store does not own.
//
// The offline pricing migration opens the metadata file directly, builds a
// staged copy, writes into the copy, and renames it over the original. None of
// that is an operation inside a projection — it replaces the projection — so it
// is deliberately unrecorded and the rename is what starts the next journal
// epoch. Keeping the wrappers named for what they are is the point: a raw
// *bbolt.Tx anywhere in this package would be a way to write without recording.
func viewRaw(db *bbolt.DB, fn func(*Tx) error) error {
	return db.View(func(tx *bbolt.Tx) error { return fn(&Tx{tx: tx}) })
}

func publishInto(db *bbolt.DB, fn func(*Tx) error) error {
	return db.Update(func(tx *bbolt.Tx) error { return fn(&Tx{tx: tx}) })
}
