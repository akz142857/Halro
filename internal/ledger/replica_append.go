package ledger

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
)

// A Replica normally projects a just-authenticated batch immediately after
// the ordering journal and confirmation watermark are durable. Retain at
// most one small batch for that handoff, never an unbounded catch-up tail.
type verifiedReplicaBatch struct {
	from    Watermark
	sum     [sha256.Size]byte
	records []Record
}

// ReplayReplica applies the same prefix as Replay. On a cache hit, compare
// the complete on-disk suffix to the bytes authenticated at append time.
// Consume it only once so no caller can mutate another reader's records.
func (l *Log) ReplayReplica(from Watermark, visit func(Record) error) (Watermark, error) {
	l.mu.Lock()
	if l.options.Replica && l.status.Load() != AccountingHealthy {
		l.mu.Unlock()
		return Watermark{}, errors.New("replica ledger requires recovery before apply")
	}
	batch := l.replicaBatch
	if batch == nil || batch.from != from || l.generation != from.Generation || l.file == nil || visit == nil {
		l.mu.Unlock()
		return l.Replay(from, visit)
	}
	defer l.mu.Unlock()
	l.replicaBatch = nil
	last := batch.records[len(batch.records)-1]
	if last.Sequence != l.sequence || last.Offset != l.offset {
		l.status.RequireRecovery()
		return Watermark{}, errors.New("replica batch no longer matches the active ledger head")
	}
	// One extra byte catches any unexpected tail, including a partial frame.
	data := make([]byte, last.Offset-from.Offset+1)
	n, err := l.file.ReadAt(data, from.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		l.status.RequireRecovery()
		return Watermark{}, fmt.Errorf("read replicated ledger suffix: %w", err)
	}
	if !errors.Is(err, io.EOF) || n != len(data)-1 || sha256.Sum256(data[:n]) != batch.sum {
		l.status.RequireRecovery()
		return Watermark{}, fmt.Errorf("%w: replicated ledger suffix changed before apply", ErrTampered)
	}
	for _, record := range batch.records {
		if err := visit(record); err != nil {
			return Watermark{}, visitError{err}
		}
	}
	return Watermark{Generation: l.generation, Sequence: l.sequence, Offset: l.offset}, nil
}

// AppendReplicated authenticates a native frame batch against the current
// Ledger chain before writing any byte, then fsyncs it.
func (l *Log) AppendReplicated(generation, firstSequence, lastSequence uint64, frames []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.options.Replica {
		return errors.New("replicated ledger append requires replica mode")
	}
	if l.file == nil {
		return errors.New("ledger is closed")
	}
	if l.status.Load() != AccountingHealthy {
		return errors.New("accounting is not healthy")
	}
	if firstSequence <= l.sequence {
		if generation != l.generation || lastSequence > l.sequence {
			return errors.New("replicated ledger batch partially overlaps the native cursor")
		}
		existing, err := ReadReplicationFrames(l.path, l.chainKey, generation, firstSequence, lastSequence)
		if err != nil {
			return err
		}
		if !bytes.Equal(existing, frames) {
			return errors.New("replicated ledger batch conflicts with durable native frames")
		}
		return nil
	}
	if generation != l.generation || firstSequence != l.sequence+1 || lastSequence < firstSequence || len(frames) == 0 {
		return errors.New("replicated ledger batch does not continue the native cursor")
	}
	verifier := &chainVerifier{
		key: append([]byte(nil), l.chainKey...), hash: l.chainHash,
		sequence: l.chainSequence, offset: l.chainOffset,
		sawFrames: l.chainSawFrames, epoch: l.chainEpoch,
	}
	defer clear(verifier.key)
	var batch *verifiedReplicaBatch
	var collect func(Record) error
	if len(frames) <= maxPayloadSize && lastSequence-firstSequence < 256 {
		batch = &verifiedReplicaBatch{
			from:    Watermark{Generation: generation, Sequence: l.sequence, Offset: l.offset},
			records: make([]Record, 0, lastSequence-firstSequence+1),
		}
		collect = func(r Record) error {
			batch.records = append(batch.records, r)
			return nil
		}
	}
	head, partial, err := scanFrom(bytes.NewReader(frames), generation, 0, l.offset, l.sequence, collect, verifier)
	if err != nil || partial || head.Sequence != lastSequence || head.Offset != l.offset+int64(len(frames)) {
		if err == nil {
			err = errors.New("replicated ledger batch has an invalid boundary")
		}
		return err
	}
	if batch != nil {
		batch.sum = sha256.Sum256(frames)
	}
	l.replicaBatch = nil
	if _, err := l.file.Seek(l.offset, io.SeekStart); err != nil {
		return err
	}
	if err := writeFull(l.durability, frames); err != nil {
		l.status.MarkUnavailable()
		return err
	}
	if err := l.durability.Sync(); err != nil {
		l.status.MarkUnavailable()
		return err
	}
	l.plainDigest.Write(frames)
	l.sequence, l.offset = head.Sequence, head.Offset
	l.chainHash, l.chainSequence, l.chainOffset = verifier.hash, verifier.sequence, verifier.offset
	l.chainSawFrames, l.chainEpoch = verifier.sawFrames, verifier.epoch
	l.replicaBatch = batch
	if l.sequence != lastSequence {
		return fmt.Errorf("replicated ledger ended at %d, want %d", l.sequence, lastSequence)
	}
	return nil
}
