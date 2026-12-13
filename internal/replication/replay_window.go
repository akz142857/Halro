package replication

import "time"

// The journal and native stores own the full history. This window avoids a
// store scan per frame on short interruptions, even after another Replica
// acknowledged the same data. Bound both tiny records and large objects.
// Access is serialized by PrimaryCoordinator.mu.
const (
	replayWindowRecords = 4096
	replayWindowBytes   = 2 * MaxPayloadBytes
)

type replayFrame struct {
	index   uint64
	encoded []byte
	since   time.Time
}

type replayWindow struct {
	slots [replayWindowRecords]replayFrame
	first uint64
	bytes int
}

func (w *replayWindow) remember(index uint64, encoded []byte, since time.Time) {
	if w.first == 0 {
		w.first = index
	}
	for w.first < index && (index-w.first >= replayWindowRecords || w.bytes+len(encoded) > replayWindowBytes) {
		old := &w.slots[w.first%replayWindowRecords]
		w.bytes -= len(old.encoded)
		*old = replayFrame{}
		w.first++
	}
	w.slots[index%replayWindowRecords] = replayFrame{index, append([]byte(nil), encoded...), since}
	w.bytes += len(encoded)
}

func (w *replayWindow) lookup(index uint64) replayFrame {
	entry := w.slots[index%replayWindowRecords]
	if entry.index != index {
		return replayFrame{}
	}
	return entry
}

// RecentFrame returns a private copy. A miss must be reconstructed and
// verified against the ordering digest, never skipped.
func (c *PrimaryCoordinator) RecentFrame(index uint64) []byte {
	c.mu.Lock()
	entry := c.replay.lookup(index)
	c.mu.Unlock()
	return append([]byte(nil), entry.encoded...)
}
