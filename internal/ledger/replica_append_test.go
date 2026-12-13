package ledger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReplayReplicaMatchesDiskAndRefusesDamage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "primary.wal")
	log, err := OpenWithOptions(path, NewStatus(), Options{ChainKey: testChainKey})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two"} {
		if _, err := log.Append(t.Context(), validReservation("evt_"+id, "att_"+id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	frames, err := ReadReplicationFrames(path, testChainKey, 1, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"normal", "modified", "trailing", "torn", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "replica.wal")
			if err := os.WriteFile(p, nil, 0600); err != nil {
				t.Fatal(err)
			}
			replica, err := OpenWithOptions(p, NewStatus(), Options{ChainKey: testChainKey, Replica: true})
			if err != nil {
				t.Fatal(err)
			}
			defer replica.Close()
			if err := replica.AppendReplicated(1, 1, 2, frames); err != nil {
				t.Fatal(err)
			}
			if replica.replicaBatch == nil {
				t.Fatal("missing verified batch")
			}
			from := Watermark{Generation: 1}
			switch mode {
			case "modified":
				_, err = replica.file.WriteAt([]byte{frames[0] ^ 1}, 0)
			case "trailing":
				_, err = replica.file.WriteAt([]byte{0}, int64(len(frames)))
			case "torn":
				err = replica.file.Truncate(int64(len(frames) - 1))
			case "canceled":
				stop := errors.New("stop")
				if _, err := replica.ReplayReplica(from, func(Record) error { return stop }); !errors.Is(err, stop) {
					t.Fatal(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			var got, want []Record
			visit := func(r Record) error { got = append(got, r); return nil }
			wm, err := replica.ReplayReplica(from, visit)
			if mode != "normal" && mode != "canceled" {
				if !errors.Is(err, ErrTampered) || len(got) != 0 {
					t.Fatalf("damaged suffix visited=%d err=%v", len(got), err)
				}
				if _, err := replica.ReplayReplica(from, visit); err == nil || len(got) != 0 {
					t.Fatal("retried a damaged tail")
				}
				return
			}
			if err != nil || replica.replicaBatch != nil {
				t.Fatalf("consume batch: %v", err)
			}
			head, err := replica.Replay(from, func(r Record) error { want = append(want, r); return nil })
			if err != nil || wm != head || len(got) != 2 || !reflect.DeepEqual(got, want) {
				t.Fatalf("fast replay=%v disk=%v err=%v", wm, head, err)
			}
		})
	}
}

// Isolate projection input after a successful replicated append. Both paths
// read the same bytes from disk. Neither time includes append, fsync or apply.
func BenchmarkReplicaProjectionInput(b *testing.B) {
	const count = 64
	path := filepath.Join(b.TempDir(), "primary.wal")
	primary, err := OpenWithOptions(path, NewStatus(), Options{ChainKey: testChainKey, MaxBatch: 1})
	if err != nil {
		b.Fatal(err)
	}
	for i := range count {
		if _, err := primary.Append(b.Context(), validReservation(fmt.Sprintf("evt_%d", i), fmt.Sprintf("att_%d", i))); err != nil {
			b.Fatal(err)
		}
	}
	if err := primary.Close(); err != nil {
		b.Fatal(err)
	}
	frames, err := ReadReplicationFrames(path, testChainKey, 1, 1, count)
	if err != nil {
		b.Fatal(err)
	}
	p := filepath.Join(b.TempDir(), "replica.wal")
	if err := os.WriteFile(p, nil, 0600); err != nil {
		b.Fatal(err)
	}
	replica, err := OpenWithOptions(p, NewStatus(), Options{ChainKey: testChainKey, Replica: true})
	if err != nil {
		b.Fatal(err)
	}
	defer replica.Close()
	if err := replica.AppendReplicated(1, 1, count, frames); err != nil {
		b.Fatal(err)
	}
	verified := replica.replicaBatch
	if verified == nil {
		b.Fatal("missing verified batch")
	}
	for _, name := range []string{"decode", "verified"} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			visit := func(Record) error { return nil }
			for b.Loop() {
				if name == "verified" {
					// Reuse only inside this serial, read-only benchmark.
					replica.replicaBatch = verified
				}
				if head, err := replica.ReplayReplica(Watermark{Generation: 1}, visit); err != nil || head.Sequence != count {
					b.Fatalf("replay: %v %v", head, err)
				}
			}
		})
	}
}
