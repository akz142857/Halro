package ledger

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The vectors come from concatenating the five pre-batching encoder outputs
// with the preceding MAC hash. Exercise the production group writer rather
// than comparing two calls to the new helper.
func TestGroupEncodingCompatibility(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.wal")
	var captured DurableBatch
	log, err := OpenWithOptions(path, NewStatus(), Options{
		ChainKey: testChainKey,
		AfterDurable: func(batch DurableBatch) (uint64, error) {
			captured = batch
			return 17, nil
		},
		WaitConfirmed: func(context.Context, uint64) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	// Synthetic payloads exercise frame boundaries, not event decoding.
	sizes := []int{0, 1, 63, 1024, 8193}
	kinds := []EventKind{EventRequestAccepted, EventReservationCreated, EventAttemptStarted, EventAttemptSettled, EventRequestFinalized}
	batch := make([]appendRequest, len(kinds))
	for i, kind := range kinds {
		batch[i] = appendRequest{
			kind: kind, version: frameVersionDeferredAccounting,
			payload: bytes.Repeat([]byte{byte(i + 1)}, sizes[i]), result: make(chan appendResult, 1),
		}
	}
	log.writeBatch(batch, time.Now())
	var offset int64
	for i, request := range batch {
		result := <-request.result
		offset += int64(chainHeaderSize + sizes[i])
		want := AppendReceipt{
			Watermark:        Watermark{Generation: 1, Sequence: uint64(i + 1), Offset: offset},
			ReplicationIndex: 17, RequiresConfirmation: i == 1 || i == 2,
		}
		if result.err != nil || result.receipt != want {
			t.Fatalf("record %d: receipt=%+v err=%v want=%+v", i, result.receipt, result.err, want)
		}
	}
	if !captured.RequiresConfirmation || captured.FirstSequence != 1 || captured.LastSequence != 5 {
		t.Fatalf("wrong replication boundary: %d–%d confirmation=%t", captured.FirstSequence, captured.LastSequence, captured.RequiresConfirmation)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(captured.Frames, data) || fmt.Sprintf("%x", sha256.Sum256(data)) != "1029533597500c714b2b775521657ee168815b9adf544754010f399caf4dcb65" {
		t.Fatalf("frame encoding changed: disk=%x replica=%x", sha256.Sum256(data), sha256.Sum256(captured.Frames))
	}
	if _, head, ok := log.ChainHead(); !ok || fmt.Sprintf("%x", head) != "a3466ec71a0a2f18d9a05f3fb5e884e7d49c25949a76fa09f6f30e123b59b2e5" {
		t.Fatalf("wrong chain head: %x", head)
	}
}
