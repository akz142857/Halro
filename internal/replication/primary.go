package replication

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

var ErrReplicationUnavailable = errors.New("replication unavailable")

// OutboundQueue keeps data frames and commit notices in separate namespaces.
// A nil QueueFrame return retains the frame until a current-term durable ACK;
// a nil QueueCommitNotice return retains the latest notice until every
// configured peer reports applied_index at or beyond it. A later notice
// subsumes an earlier one.
// Network delivery itself may be asynchronous.
type OutboundQueue interface {
	QueueFrame(index uint64, encoded []byte) error
	QueueCommitNotice(confirmedIndex uint64, encoded []byte) error
	Acknowledge(nodeID string, durableIndex, appliedIndex uint64)
}

type LocalCommit struct {
	Index                uint64
	Encoded              []byte
	ReplicationAvailable bool
}

type PrimaryProgress struct {
	DurableIndex    uint64
	ConfirmedIndex  uint64
	OrderingHeadMAC [sha256.Size]byte
	Projection      ProjectionState
}

// PrimaryStateWriter atomically publishes the complete authenticated member
// progress. Returning nil must mean the state file and its directory entry are
// durable. Both local durability and quorum confirmation pass through it so
// state.json is a live watermark rather than merely a restart lower bound.
type PrimaryStateWriter func(progress PrimaryProgress) error

// PrimaryCoordinator is the single global index allocator shared by all four
// store commit paths. RecordDurable must be called only after the source bytes'
// fsync and before that store reports success to its caller.
type PrimaryCoordinator struct {
	mu                    sync.Mutex
	clusterID             string
	incarnation           string
	nodeID                string
	term                  uint64
	journal               *OrderingJournal
	confirmations         *ConfirmationTracker
	outbound              OutboundQueue
	persistState          PrimaryStateWriter
	confirmed             uint64
	projection            ProjectionState
	available             bool
	unavailable           error
	changed               chan struct{}
	replay                replayWindow
	disconnected          bool
	resumeAt              uint64
	blocked               atomic.Bool
	confirmationTimes     DurationHistogram
	lastConfirmedAt       time.Time
	pendingNotice         []byte
	pendingNoticeIndex    uint64
	failedFrameIndex      uint64
	peerApplied           map[string]uint64
	noticeUnavailable     bool
	manualUnavailable     error
	poisoned              error
	availabilityEvents    []AvailabilityTransitionEvent
	availabilityStartedAt time.Time
	availabilitySequence  uint64
	availabilityDropped   uint64
}

const maxAvailabilityTransitionEvents = 128

type AvailabilityTransitionEvent struct {
	Sequence uint64    `json:"sequence"`
	At       time.Time `json:"at"`
	From     string    `json:"from"`
	To       string    `json:"to"`
	Reason   string    `json:"reason"`
}

type AvailabilityTransitionHistory struct {
	CoordinatorStartedAt time.Time                     `json:"coordinator_started_at"`
	Current              string                        `json:"current"`
	Dropped              uint64                        `json:"dropped"`
	Events               []AvailabilityTransitionEvent `json:"events"`
}

// NewPrimaryCoordinator accepts the exact encoded frames for any authenticated
// ordering suffix above confirmed. Callers reconstruct those bytes from the
// four stores during startup; omitting a non-empty suffix fails closed instead
// of either losing it or pretending it was confirmed.
func NewPrimaryCoordinator(clusterID, incarnation, nodeID string, term, confirmed uint64, peers []string, journal *OrderingJournal, outbound OutboundQueue, persistState PrimaryStateWriter, recovered ...LocalCommit) (*PrimaryCoordinator, error) {
	return newPrimaryCoordinator(clusterID, incarnation, nodeID, term, confirmed, peers, journal, outbound, persistState, nil, recovered)
}

// RecoverPrimaryCoordinator validates the complete startup suffix before
// publishing state. Only the bounded replay window stays in memory. The
// manager starts later and each stream fetches anything older from storage.
func RecoverPrimaryCoordinator(state MemberState, peers []string, journal *OrderingJournal, outbound OutboundQueue, persistState PrimaryStateWriter, source DurableSource) (*PrimaryCoordinator, error) {
	replay, err := preparePrimaryReplay(state.ClusterID, state.Incarnation, state.ConfirmedIndex, journal, source)
	if err != nil {
		return nil, err
	}
	return newPrimaryCoordinator(state.ClusterID, state.Incarnation, state.NodeID, state.Term, state.ConfirmedIndex, peers, journal, outbound, persistState, replay, nil)
}

func newPrimaryCoordinator(clusterID, incarnation, nodeID string, term, confirmed uint64, peers []string, journal *OrderingJournal, outbound OutboundQueue, persistState PrimaryStateWriter, replay suffixReplay, recovered []LocalCommit) (*PrimaryCoordinator, error) {
	if journal == nil || outbound == nil || persistState == nil {
		return nil, errors.New("primary coordinator requires an ordering journal, outbound queue and state writer")
	}
	if len(nodeID) == 0 || len(nodeID) > MaxIdentityBytes {
		return nil, errors.New("primary coordinator node identity is invalid")
	}
	index, journalTerm, _ := journal.Head()
	if index < confirmed {
		return nil, fmt.Errorf("primary coordinator confirmed index %d exceeds ordering head %d", confirmed, index)
	}
	if journalTerm > term {
		return nil, errors.New("primary coordinator term is behind its ordering journal")
	}
	established := false
	if confirmed > 0 {
		record, recordErr := journal.Record(confirmed)
		if recordErr != nil {
			return nil, fmt.Errorf("read confirmed ordering record: %w", recordErr)
		}
		established = record.Term == term
	}
	tracker, err := NewConfirmationTracker(clusterID, incarnation, term, confirmed, peers, established)
	if err != nil {
		return nil, err
	}
	cursors, err := journal.StoreCursorsThrough(confirmed)
	if err != nil {
		return nil, fmt.Errorf("reconstruct confirmed primary projection: %w", err)
	}
	metadataCursor := cursors[StoreMetadata-StoreLedger]
	projection := ProjectionState{Index: confirmed, MetadataEpoch: metadataCursor.Generation, MetadataSequence: metadataCursor.Sequence}
	coordinator := &PrimaryCoordinator{
		clusterID: clusterID, incarnation: incarnation, nodeID: nodeID, term: term, journal: journal,
		confirmations: tracker, outbound: outbound, persistState: persistState,
		confirmed: confirmed, projection: projection, available: true, changed: make(chan struct{}), availabilityStartedAt: time.Now().UTC(),
		peerApplied: make(map[string]uint64, len(peers)),
	}
	for _, peer := range peers {
		coordinator.peerApplied[peer] = 0
	}
	expectedIndex := confirmed
	register := func(commit LocalCommit) error {
		expectedIndex++
		if commit.Index != expectedIndex {
			return fmt.Errorf("recovered frame index %d does not continue %d", commit.Index, expectedIndex-1)
		}
		frame, digest, decodeErr := UnmarshalFrameAndDigest(commit.Encoded)
		if decodeErr != nil {
			return fmt.Errorf("decode recovered frame %d: %w", commit.Index, decodeErr)
		}
		record, recordErr := journal.Record(expectedIndex)
		if recordErr != nil {
			return recordErr
		}
		if frame.Index != expectedIndex || frame.ClusterID != clusterID || frame.Incarnation != incarnation || frame.Term != term ||
			record.Term != frame.Term || record.ConfirmedIndex != frame.ConfirmedIndex || !bytes.Equal(record.Metadata, frame.Metadata) ||
			record.FrameDigest != digest || record.Kind != frame.Kind || record.Store != frame.Store ||
			record.StoreGeneration != frame.StoreGeneration || record.StoreSequenceFirst != frame.StoreSequenceFirst ||
			record.StoreSequenceLast != frame.StoreSequenceLast {
			return fmt.Errorf("recovered frame %d does not match its authenticated ordering record", expectedIndex)
		}
		if registerErr := tracker.Register(frame); registerErr != nil {
			return fmt.Errorf("register recovered frame %d: %w", expectedIndex, registerErr)
		}
		coordinator.replay.remember(expectedIndex, commit.Encoded, time.Time{})
		return nil
	}
	if replay != nil {
		if err := replay(register); err != nil {
			return nil, err
		}
	} else {
		for _, commit := range recovered {
			if err := register(commit); err != nil {
				return nil, err
			}
		}
	}
	if expectedIndex != index {
		return nil, fmt.Errorf("primary coordinator needs %d recovered suffix frames, got %d", index-confirmed, expectedIndex-confirmed)
	}
	_, _, orderingHead := journal.Head()
	if err := persistState(PrimaryProgress{DurableIndex: index, ConfirmedIndex: confirmed, OrderingHeadMAC: orderingHead, Projection: projection}); err != nil {
		return nil, fmt.Errorf("persist recovered primary member state: %w", err)
	}
	// Authenticate the complete suffix before any network-visible enqueue. A
	// corrupt later record must not leak a verified prefix to peers.
	for _, commit := range recovered {
		if queueErr := outbound.QueueFrame(commit.Index, append([]byte(nil), commit.Encoded...)); queueErr != nil {
			coordinator.noteFrameQueueFailure(commit.Index, queueErr)
		}
	}
	if confirmed > 0 && established {
		if err := coordinator.queueCommitNotice(confirmed); err != nil {
			coordinator.noticeUnavailable = true
			coordinator.unavailable = err
			coordinator.setAvailability(false, "notice_queue_failed")
		}
	}
	return coordinator, nil
}

func (c *PrimaryCoordinator) RecordDurable(frame Frame) (LocalCommit, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.poisoned != nil {
		return LocalCommit{}, fmt.Errorf("primary coordinator requires restart after an uncertain durable transition: %w", c.poisoned)
	}
	if c.manualUnavailable != nil {
		return LocalCommit{}, fmt.Errorf("%w: %v", ErrReplicationUnavailable, c.manualUnavailable)
	}
	index, _, _ := c.journal.Head()
	frame.Index = index + 1
	frame.Term = c.term
	frame.ConfirmedIndex = c.confirmed
	frame.ClusterID = c.clusterID
	frame.Incarnation = c.incarnation
	encoded, digest, err := frame.MarshalBinaryAndDigest()
	if err != nil {
		return LocalCommit{}, err
	}
	record := OrderingRecord{
		Kind: frame.Kind, Store: frame.Store, Index: frame.Index, Term: frame.Term,
		ConfirmedIndex: frame.ConfirmedIndex, Metadata: append([]byte(nil), frame.Metadata...),
		StoreGeneration:    frame.StoreGeneration,
		StoreSequenceFirst: frame.StoreSequenceFirst, StoreSequenceLast: frame.StoreSequenceLast,
		FrameDigest: digest,
	}
	persistedRecord, err := c.journal.Append(record)
	if err != nil {
		return LocalCommit{}, err
	}
	if err := c.confirmations.Register(frame); err != nil {
		c.poisoned = err
		c.setAvailability(false, "poisoned")
		c.unavailable = err
		c.signalChanged()
		return LocalCommit{}, fmt.Errorf("register durable frame: %w", err)
	}
	if err := c.persistState(PrimaryProgress{DurableIndex: frame.Index, ConfirmedIndex: c.confirmed, OrderingHeadMAC: persistedRecord.MAC, Projection: c.projection}); err != nil {
		c.poisoned = err
		c.setAvailability(false, "state_persist_failed")
		c.unavailable = err
		c.signalChanged()
		return LocalCommit{}, fmt.Errorf("persist primary durable watermark: %w", err)
	}
	c.replay.remember(frame.Index, encoded, time.Now())
	commit := LocalCommit{Index: frame.Index, Encoded: encoded, ReplicationAvailable: c.available}
	if err := c.outbound.QueueFrame(frame.Index, append([]byte(nil), encoded...)); err != nil {
		c.noteFrameQueueFailure(frame.Index, err)
		commit.ReplicationAvailable = false
		c.signalChanged()
	}
	return commit, nil
}

func (c *PrimaryCoordinator) Acknowledge(ack Acknowledgement) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.poisoned != nil {
		return c.confirmed, fmt.Errorf("primary coordinator requires restart after an uncertain durable transition: %w", c.poisoned)
	}
	if c.manualUnavailable != nil {
		return c.confirmed, fmt.Errorf("%w: %v", ErrReplicationUnavailable, c.manualUnavailable)
	}
	confirmed, err := c.confirmations.Acknowledge(ack)
	if err != nil {
		return c.confirmed, err
	}
	advanced := confirmed != c.confirmed
	if advanced {
		durableIndex, _, orderingHead := c.journal.Head()
		projection, projectionErr := c.projectionThrough(confirmed)
		if projectionErr != nil {
			c.poisoned = projectionErr
			c.setAvailability(false, "projection_failed")
			c.unavailable = projectionErr
			c.signalChanged()
			return c.confirmed, fmt.Errorf("reconstruct confirmed primary projection: %w", projectionErr)
		}
		if err := c.persistState(PrimaryProgress{DurableIndex: durableIndex, ConfirmedIndex: confirmed, OrderingHeadMAC: orderingHead, Projection: projection}); err != nil {
			c.poisoned = err
			c.setAvailability(false, "confirmation_persist_failed")
			c.unavailable = err
			c.signalChanged()
			return c.confirmed, fmt.Errorf("persist confirmed member state: %w", err)
		}
		c.projection = projection
	}
	c.outbound.Acknowledge(ack.NodeID, ack.DurableIndex, ack.AppliedIndex)
	if ack.AppliedIndex > c.peerApplied[ack.NodeID] {
		c.peerApplied[ack.NodeID] = ack.AppliedIndex
	}
	resumed := c.resumeAt != 0 && ack.Index >= c.resumeAt
	if resumed {
		c.resumeAt = 0
	}
	noticeAcknowledged := false
	if c.pendingNoticeIndex > 0 && ack.AppliedIndex >= c.pendingNoticeIndex && c.noticeUnavailable {
		// One Replica has applied the notice, even if its enqueue failed
		// while that stream was catching up. Keep it for the other peer.
		c.noticeUnavailable = false
		noticeAcknowledged = true
	}
	if c.pendingNoticeIndex > 0 && c.allPeersApplied(c.pendingNoticeIndex) {
		c.pendingNotice = nil
		c.pendingNoticeIndex = 0
		c.noticeUnavailable = false
		noticeAcknowledged = true
	}
	changed := advanced || resumed || noticeAcknowledged
	if advanced {
		now := time.Now()
		c.lastConfirmedAt = now
		// Only visit newly confirmed records still in the timing window.
		// Duplicate ACKs and earlier progress from the slower peer cost O(1).
		for index := max(c.confirmed+1, c.replay.first); index <= confirmed; index++ {
			if since := c.replay.lookup(index).since; !since.IsZero() {
				c.confirmationTimes.observe(now.Sub(since))
			}
		}
		c.confirmed = confirmed
	}
	if c.failedFrameIndex > 0 && confirmed >= c.failedFrameIndex {
		c.failedFrameIndex = 0
	}
	if advanced && !c.allPeersApplied(confirmed) {
		if noticeErr := c.queueCommitNotice(confirmed); noticeErr != nil {
			c.noticeUnavailable = true
			c.unavailable = noticeErr
		} else {
			c.noticeUnavailable = false
		}
	}
	c.refreshAvailability()
	if changed {
		c.signalChanged()
	}
	return confirmed, nil
}

// projectionThrough advances only across newly confirmed records. Replaying the
// full ordering prefix for every ACK would make confirmation quadratic.
func (c *PrimaryCoordinator) projectionThrough(confirmed uint64) (ProjectionState, error) {
	projection := c.projection
	for index := c.confirmed + 1; index <= confirmed; index++ {
		record, err := c.journal.Record(index)
		if err != nil {
			return ProjectionState{}, err
		}
		if record.Kind != KindData || record.Store != StoreMetadata {
			continue
		}
		if projection.MetadataEpoch == 0 {
			if record.StoreSequenceFirst != 1 {
				return ProjectionState{}, fmt.Errorf("ordering metadata begins at sequence %d", record.StoreSequenceFirst)
			}
		} else if projection.MetadataEpoch != record.StoreGeneration || projection.MetadataSequence+1 != record.StoreSequenceFirst {
			return ProjectionState{}, errors.New("ordering metadata range does not continue its confirmed cursor")
		}
		projection.MetadataEpoch = record.StoreGeneration
		projection.MetadataSequence = record.StoreSequenceLast
	}
	projection.Index = confirmed
	return projection, nil
}

func (c *PrimaryCoordinator) MarkUnavailable(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cause == nil {
		cause = ErrReplicationUnavailable
	}
	c.setAvailability(false, "manual_unavailable")
	c.manualUnavailable = cause
	c.unavailable = cause
	c.signalChanged()
}

// FreezeForStepdown atomically verifies the handoff prefix and prevents every
// later old-term ordering append or ACK advance. A native store hook already
// in flight may fail after its own fsync; startup recovery treats that as an
// unordered tail and removes it before the member can serve again.
func (c *PrimaryCoordinator) FreezeForStepdown(expectedIndex uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.poisoned != nil {
		return fmt.Errorf("primary coordinator requires restart after an uncertain durable transition: %w", c.poisoned)
	}
	head, _, _ := c.journal.Head()
	if head != expectedIndex || c.confirmed != expectedIndex {
		return fmt.Errorf("planned stepdown target index %d does not match Primary durable/confirmed prefix %d/%d", expectedIndex, head, c.confirmed)
	}
	c.manualUnavailable = errors.New("planned stepdown frozen")
	c.setAvailability(false, "planned_stepdown")
	c.unavailable = c.manualUnavailable
	c.signalChanged()
	return nil
}

func (c *PrimaryCoordinator) MarkAvailable() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.manualUnavailable = nil
	c.refreshAvailability()
	c.signalChanged()
}

// SyncTransport reads the registry under the coordinator lock so a delayed
// close callback cannot override a newer session. Connectivity alone never
// clears an enqueue failure, a durable promise, or an uncertain publication.
func (c *PrimaryCoordinator) SyncTransport(connected func() bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	disconnected := !connected()
	if c.disconnected == disconnected {
		return
	}
	c.disconnected = disconnected
	if !disconnected {
		// A returning peer may be far behind. Require a fresh current-term
		// ACK through this fixed prefix before reopening admission.
		c.resumeAt, _, _ = c.journal.Head()
	}
	c.refreshAvailability()
	c.signalChanged()
}

// Available is the cheap admission hint. Only WaitConfirmed authorizes
// work requiring a durable quorum.
func (c *PrimaryCoordinator) Available() bool { return !c.blocked.Load() }

// RetryNotice resends only the cumulative watermark. Each session already
// owns ordered replay from the journal. Broadcasting the entire backlog
// here would block live commits under mu and overload the healthy peer.
func (c *PrimaryCoordinator) RetryNotice() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var err error
	switch {
	case len(c.pendingNotice) > 0:
		err = c.outbound.QueueCommitNotice(c.pendingNoticeIndex, append([]byte(nil), c.pendingNotice...))
	case c.resumeAt > 0 && c.resumeAt == c.confirmed:
		// Quiet, already applied stream: elicit an ACK without inventing
		// a new log entry or treating a Hello as durable confirmation.
		err = c.queueCommitNotice(c.confirmed)
	default:
		return nil
	}
	c.noticeUnavailable = err != nil
	if err != nil {
		c.unavailable = err
	}
	c.refreshAvailability()
	c.signalChanged()
	return err
}

func (c *PrimaryCoordinator) Status() (confirmed uint64, available bool, cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.confirmed, c.available, c.unavailable
}

func (c *PrimaryCoordinator) AvailabilityTransitions() AvailabilityTransitionHistory {
	c.mu.Lock()
	defer c.mu.Unlock()
	return AvailabilityTransitionHistory{
		CoordinatorStartedAt: c.availabilityStartedAt, Current: availabilityName(c.available), Dropped: c.availabilityDropped,
		Events: append([]AvailabilityTransitionEvent(nil), c.availabilityEvents...),
	}
}

func (c *PrimaryCoordinator) ConfirmationTelemetry() ConfirmationTelemetry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return ConfirmationTelemetry{DurableToConfirmed: c.confirmationTimes, LastConfirmedAt: c.lastConfirmedAt}
}

// RequireLedgerConfirmed is the Roll gate: a generation may become a sealed
// structural object only after its final native frame is confirmed.
func (c *PrimaryCoordinator) RequireLedgerConfirmed(generation, lastSequence uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	baseline := c.journal.BaselineCursors()[StoreLedger-StoreLedger]
	if baseline.Generation == generation && baseline.Sequence == lastSequence {
		return nil
	}
	head, _, _ := c.journal.Head()
	for index := head; index > 0; index-- {
		record, err := c.journal.Record(index)
		if err != nil {
			return err
		}
		if record.Kind == KindData && record.Store == StoreLedger && record.StoreGeneration == generation && record.StoreSequenceLast == lastSequence {
			if index > c.confirmed {
				return fmt.Errorf("%w: ledger generation %d ends at unconfirmed index %d", ErrReplicationUnavailable, generation, index)
			}
			return nil
		}
	}
	return errors.New("ledger Roll cursor is absent from the authenticated replication order")
}

func (c *PrimaryCoordinator) PendingCommitNotice() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.pendingNotice...)
}

func (c *PrimaryCoordinator) WaitConfirmed(ctx context.Context, index uint64) error {
	return c.waitConfirmed(ctx, index, false)
}

// WaitStartup tolerates temporary disconnects and queue pressure while a
// recovered leadership anchor is being replayed. Request waiters fail fast.
func (c *PrimaryCoordinator) WaitStartup(ctx context.Context, index uint64) error {
	return c.waitConfirmed(ctx, index, true)
}

func (c *PrimaryCoordinator) waitConfirmed(ctx context.Context, index uint64, startup bool) error {
	for {
		c.mu.Lock()
		if index <= c.confirmed && (!startup || c.available) {
			c.mu.Unlock()
			return nil
		}
		if !c.available && (!startup || c.manualUnavailable != nil || c.poisoned != nil) {
			cause := c.unavailable
			c.mu.Unlock()
			return fmt.Errorf("%w: %v", ErrReplicationUnavailable, cause)
		}
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (c *PrimaryCoordinator) signalChanged() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *PrimaryCoordinator) noteFrameQueueFailure(index uint64, cause error) {
	if index > c.failedFrameIndex {
		c.failedFrameIndex = index
	}
	c.setAvailability(false, "frame_queue_failed")
	c.unavailable = cause
}

func (c *PrimaryCoordinator) allPeersApplied(index uint64) bool {
	for _, applied := range c.peerApplied {
		if applied < index {
			return false
		}
	}
	return true
}

func (c *PrimaryCoordinator) queueCommitNotice(confirmed uint64) error {
	notice, err := (CommitNotice{
		ClusterID: c.clusterID, Incarnation: c.incarnation, NodeID: c.nodeID,
		Term: c.term, ConfirmedIndex: confirmed,
	}).MarshalBinary()
	if err != nil {
		return err
	}
	c.pendingNotice = append([]byte(nil), notice...)
	c.pendingNoticeIndex = confirmed
	return c.outbound.QueueCommitNotice(confirmed, append([]byte(nil), notice...))
}

func (c *PrimaryCoordinator) refreshAvailability() {
	next := !c.disconnected && c.resumeAt == 0 && c.failedFrameIndex == 0 && !c.noticeUnavailable && c.manualUnavailable == nil && c.poisoned == nil
	reason := "recovered"
	switch {
	case c.poisoned != nil:
		reason = "poisoned"
	case c.manualUnavailable != nil:
		reason = "manual_unavailable"
	case c.disconnected:
		reason = "no_replica_session"
		c.unavailable = ErrPeerNotConnected
	case c.resumeAt != 0:
		reason = "awaiting_replica_ack"
		c.unavailable = ErrPeerCatchingUp
	case c.failedFrameIndex != 0:
		reason = "frame_queue_failed"
	case c.noticeUnavailable:
		reason = "notice_queue_failed"
	}
	c.setAvailability(next, reason)
	if c.available {
		c.unavailable = nil
	}
}

func availabilityName(available bool) string {
	if available {
		return "replicating"
	}
	return "unavailable"
}

// setAvailability runs under the coordinator lock, after the operation that
// changed the state. It never performs I/O or exposes arbitrary error text.
func (c *PrimaryCoordinator) setAvailability(next bool, reason string) {
	previous := c.available
	c.available = next
	c.blocked.Store(!next)
	if previous == next {
		return
	}
	c.availabilitySequence++
	if len(c.availabilityEvents) == maxAvailabilityTransitionEvents {
		copy(c.availabilityEvents, c.availabilityEvents[1:])
		c.availabilityEvents = c.availabilityEvents[:maxAvailabilityTransitionEvents-1]
		c.availabilityDropped++
	}
	c.availabilityEvents = append(c.availabilityEvents, AvailabilityTransitionEvent{
		Sequence: c.availabilitySequence, At: time.Now().UTC(), From: availabilityName(previous), To: availabilityName(next), Reason: reason,
	})
}

func ReplicationRetryAfter() time.Duration { return time.Second }
