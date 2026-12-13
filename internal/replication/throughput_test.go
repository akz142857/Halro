package replication

import "testing"

// Register a backlog before a single cumulative ACK, as on reconnect.
func BenchmarkCumulativeConfirmation(b *testing.B) {
	tracker, err := NewConfirmationTracker("production-a", "inc_01", 7, 1, []string{"halro-1", "halro-2"}, true)
	if err != nil {
		b.Fatal(err)
	}
	frame := testConfirmationFrame(2, KindData)
	b.ReportAllocs()
	for b.Loop() {
		for range 256 {
			if err := tracker.Register(frame); err != nil {
				b.Fatal(err)
			}
			frame.Index++
		}
		if _, err := tracker.Acknowledge(testAcknowledgement("halro-1", frame.Index-1)); err != nil {
			b.Fatal(err)
		}
	}
}

type copyingSender struct{ last []byte }

func (s *copyingSender) SendFrame(_ string, _ uint64, encoded []byte) error {
	s.last = append([]byte(nil), encoded...)
	return nil
}
func (s *copyingSender) SendCommitNotice(string, uint64, []byte) error { return nil }

func BenchmarkTwoReplicaFanout(b *testing.B) {
	sender := &copyingSender{}
	outbound, err := NewConnectionOutbound([]string{"halro-1", "halro-2"}, sender)
	if err != nil {
		b.Fatal(err)
	}
	payload := make([]byte, 64<<10)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		if err := outbound.QueueFrame(1, payload); err != nil {
			b.Fatal(err)
		}
	}
}
