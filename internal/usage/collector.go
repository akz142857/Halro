package usage

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akz142857/Halro/internal/ledger"
)

type Replayer interface {
	Replay(ledger.Watermark, func(ledger.Record) error) (ledger.Watermark, error)
}

type CollectorStats struct {
	QueueDepth    int
	QueueCapacity int
	Dropped       uint64
	Lagging       bool
	// FlushFailures counts history writes that failed and were retried.
	FlushFailures uint64
}

// Flush policy for the history index: a batch is written when it is this old
// or this large, whichever comes first. Both bound what Usage holds in memory
// between two writes, and the interval bounds how far the index trails the
// Ledger.
const (
	historyFlushInterval = 250 * time.Millisecond
	historyFlushRecords  = 2000
	// replayChunkRecords bounds how many records one Ledger walk collects
	// while it holds the Ledger's writer mutex.
	replayChunkRecords = 2000
)

var errReplayChunkFull = errors.New("usage replay chunk is full")

// Collector keeps derivative Usage aggregation off the durable append path.
// Queue overflow drops only derivative notifications and marks the collector
// lagging; CatchUp reconstructs the gap from the authoritative Ledger.
type Collector struct {
	aggregate *Aggregate
	replayer  Replayer
	queue     chan ledger.Record
	// ready wakes Run when Observe has queued something. Run does not take
	// records off the queue itself: it drains it under applyMu, as CatchUp
	// does, so a record is never held outside the lock where a concurrent
	// drain could apply the records behind it first.
	ready     chan struct{}
	applyMu   sync.Mutex
	lagging   atomic.Bool
	dropped   atomic.Uint64
	flushFail atomic.Uint64
	building  atomic.Bool
	// replayChunk is replayChunkRecords outside tests.
	replayChunk int
}

// NewCollector starts lagging: the aggregate resumes from the history index's
// watermark, which is usually behind the Ledger head, and a live record
// applied before CatchUp has replayed the gap would advance the watermark past
// records nobody applied. Live records are therefore dropped until the first
// CatchUp, which reads them back from the Ledger in order.
func NewCollector(aggregate *Aggregate, replayer Replayer, capacity int) (*Collector, error) {
	if aggregate == nil || replayer == nil || capacity < 1 {
		return nil, errors.New("aggregate, replayer, and positive queue capacity are required")
	}
	collector := &Collector{
		aggregate: aggregate, replayer: replayer, queue: make(chan ledger.Record, capacity),
		ready: make(chan struct{}, 1), replayChunk: replayChunkRecords,
	}
	collector.lagging.Store(true)
	return collector, nil
}

func (c *Collector) Observe(record ledger.Record) {
	select {
	case c.queue <- record:
	default:
		c.dropped.Add(1)
		c.lagging.Store(true)
	}
	select {
	case c.ready <- struct{}{}:
	default:
	}
}

func (c *Collector) Run(ctx context.Context) {
	ticker := time.NewTicker(historyFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ready:
			// Taking a record off the queue and then waiting for applyMu let
			// CatchUp, holding the lock, drain the records queued behind it
			// first. The held record then arrived behind the watermark, was
			// refused as out of order and was lost — replay resumes from the
			// watermark — and the index silently lost a request every time.
			c.applyMu.Lock()
			more := c.drainUpToLocked(historyFlushRecords)
			c.applyMu.Unlock()
			if more {
				// Bounded so a sustained stream cannot hold applyMu, or grow
				// the batch, indefinitely; the rest is taken on the next turn.
				select {
				case c.ready <- struct{}{}:
				default:
				}
			}
			if c.aggregate.PendingRecords() >= historyFlushRecords {
				c.flush()
			}
		case <-ticker.C:
			c.flush()
		case <-ctx.Done():
			c.flush()
			return
		}
	}
}

// flush writes the pending batch. A failure leaves the batch in the aggregate
// and puts the collector into the same state as a dropped record: lagging, so
// live records stop being applied and the maintenance tick's CatchUp writes the
// batch and replays the gap from the Ledger once the write succeeds again.
//
// Retrying with live records still being applied was the alternative, and it
// is unbounded: every failed write hands its batch back, so at any arrival rate
// slower than a failing write the batch grew with every request for as long as
// the failure lasted — about 1.2 KB of heap per request, until the process ran
// out of memory. Only arrivals fast enough to overflow the queue stopped it.
func (c *Collector) flush() {
	if err := c.aggregate.Flush(); err != nil {
		c.flushFail.Add(1)
		c.lagging.Store(true)
	}
}

// Build is the catch-up that opens a runtime: it replays the Ledger from the
// index's watermark, which on the first start after an upgrade is the whole
// Ledger. While it runs, Building reports true so readers serve what the index
// already holds instead of waiting for the build.
func (c *Collector) Build(ctx context.Context) error {
	c.building.Store(true)
	defer c.building.Store(false)
	return c.CatchUp(ctx)
}

// Building reports whether the opening catch-up is still running.
func (c *Collector) Building() bool {
	return c.building.Load()
}

func (c *Collector) CatchUp(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.applyMu.Lock()
	defer c.applyMu.Unlock()
	// A batch a failed write handed back goes first. Replaying the Ledger on
	// top of it would apply more records only to hand them back too, so while
	// the write still fails nothing more is applied and the collector stays
	// lagging.
	if err := c.aggregate.Flush(); err != nil {
		c.flushFail.Add(1)
		c.lagging.Store(true)
		return err
	}
	for {
		baseline := c.dropped.Load()
		c.drainLocked()
		// Always replay the suffix: a worker may already have dequeued a
		// durable record while waiting for applyMu, so queue depth alone is not
		// a sufficient read barrier.
		if err := c.replayToHead(ctx); err != nil {
			c.lagging.Store(true)
			return err
		}
		// Notifications queued after Replay took its snapshot may be NEWER
		// than its head. Leave them for Run, under the same applyMu. Draining
		// while lagging here used to discard that suffix permanently.
		if err := c.aggregate.Flush(); err != nil {
			c.flushFail.Add(1)
			c.lagging.Store(true)
			return err
		}
		// Clear first, then validate. An overflow during the write forces
		// another replay. One after the check sets lagging for the next drain.
		c.lagging.Store(false)
		if c.dropped.Load() == baseline {
			return nil
		}
		c.lagging.Store(true)
	}
}

// replayToHead applies the Ledger from the index watermark to its head, one
// bounded chunk per Replay. Replay holds the Ledger's writer mutex for its whole
// walk, so a walk that also applied and wrote history would stall every append
// for as long as the gap takes — on the first start after an upgrade, the whole
// Ledger. Each walk therefore only collects a chunk and stops; the chunk is
// applied and written after the lock is released, and the next walk resumes
// after its last record. Memory stays one chunk deep.
func (c *Collector) replayToHead(ctx context.Context) error {
	from := c.aggregate.Watermark()
	var chunk []ledger.Record
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk = chunk[:0]
		_, err := c.replayer.Replay(from, func(record ledger.Record) error {
			if len(chunk) == c.replayChunk {
				return errReplayChunkFull
			}
			// Most read barriers see zero records. For a backlog, reserve
			// the chunk only once a small suffix proves insufficient.
			if len(chunk) == 32 && cap(chunk) < c.replayChunk {
				full := make([]ledger.Record, len(chunk), c.replayChunk)
				copy(full, chunk)
				chunk = full
			}
			chunk = append(chunk, record)
			return nil
		})
		if err != nil && !errors.Is(err, errReplayChunkFull) {
			return err
		}
		for _, record := range chunk {
			if err := c.aggregate.Apply(record); err != nil {
				return err
			}
			if err := c.aggregate.FlushIfFull(); err != nil {
				return err
			}
		}
		if err == nil {
			return nil
		}
		last := chunk[len(chunk)-1]
		from = ledger.Watermark{Generation: last.Generation, Offset: last.Offset, Sequence: last.Sequence}
	}
}

func (c *Collector) drainLocked() {
	c.drainUpToLocked(0)
}

// drainUpToLocked applies queued records in order, at most limit of them when
// limit is positive, and reports whether the queue still held more.
func (c *Collector) drainUpToLocked(limit int) bool {
	for taken := 0; limit <= 0 || taken < limit; taken++ {
		select {
		case record := <-c.queue:
			if !c.lagging.Load() {
				// Replay can overlap notifications, including records older
				// than the bounded event-ID cache. Never advance past a gap.
				head := c.aggregate.Watermark().Sequence
				if record.Sequence <= head {
					continue
				}
				if record.Sequence != head+1 {
					c.lagging.Store(true)
					continue
				}
				if err := c.aggregate.Apply(record); err != nil {
					c.lagging.Store(true)
				}
			}
		default:
			return false
		}
	}
	return len(c.queue) > 0
}

func (c *Collector) Stats() CollectorStats {
	return CollectorStats{QueueDepth: len(c.queue), QueueCapacity: cap(c.queue), Dropped: c.dropped.Load(), Lagging: c.lagging.Load(), FlushFailures: c.flushFail.Load()}
}
