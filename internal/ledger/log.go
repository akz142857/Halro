package ledger

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const (
	frameMagic          = "HLDG"
	frameVersionLegacy  = 1
	frameVersionCurrent = 2
	// frameVersionPeriod marks events that carry the accounting period's own
	// identity — its zone, version and UTC bounds — so a reader can reconstruct
	// the boundary a charge was filed against without consulting any setting.
	frameVersionPeriod = 3
	// frameVersionLedgerIntegrity (ADR 0016) is epoch 4, not 3: the
	// accounting-timezone work already shipped epoch 3 for period identity
	// before this guarantee existed, so the MAC/chain guarantee starts one
	// epoch later than originally proposed. Every event this build writes is
	// promoted to this epoch — eventFrameVersion no longer branches by event
	// shape, so there is no window where some new frames are authenticated
	// and others are not.
	frameVersionLedgerIntegrity = 4
	// frameVersionRunAttribution introduces Work Unit and Run lifecycle events
	// and nullable attribution on the existing request/attempt events. It keeps
	// the epoch-4 authenticated frame shape; the new epoch is a reader gate for
	// event semantics, not a weakening or replacement of the chain.
	frameVersionRunAttribution = 5
	// frameVersionDeferredAccounting prevents older readers from dropping
	// resource request finalization and mixed usage semantics during replay.
	frameVersionDeferredAccounting = 6
	frameHeaderSize                = 24
	// chainPreviousHashSize and chainMACSize are appended after the base
	// 24-byte header for epoch 4 only. The CRC32 field keeps its original
	// meaning and byte range (header[4:20]||payload) unchanged by their
	// presence — it is the cheap check that distinguishes a torn tail from a
	// corrupt frame, and it is evaluated before the MAC.
	chainPreviousHashSize = 32
	chainMACSize          = 32
	chainHeaderSize       = frameHeaderSize + chainPreviousHashSize + chainMACSize
	maxPayloadSize        = 1 << 20
)

// ReplicationFormatVersion is the Ledger reader/writer epoch advertised in an
// HA Hello. Keep it tied to the actual frame writer rather than duplicating a
// number in the app runtime.
func ReplicationFormatVersion() uint16 { return uint16(frameVersionDeferredAccounting) }

var ErrCorrupt = errors.New("ledger is corrupt")
var ErrUnsupportedVersion = errors.New("ledger version is unsupported")

// ErrTampered is distinct from ErrCorrupt: a CRC failure in the tail
// position is a partial write (recovery repairs it by truncation); a frame
// that passes CRC and fails its MAC, or whose previous-hash does not match
// the running chain, means bytes that were once durably committed no longer
// match what the chain says they should be. That is not something an open
// can silently truncate past.
var ErrTampered = errors.New("ledger chain integrity check failed")

// visitError tags an error as the caller's, raised by the visit callback,
// rather than the log's own. scan cannot tell the two apart once it returns a
// bare error, and the distinction decides whether a failed replay condemns the
// ledger. Unwrap is preserved, so callers still match on their own sentinels
// (context.Canceled above all) exactly as before.
type visitError struct{ err error }

func (e visitError) Error() string { return e.err.Error() }
func (e visitError) Unwrap() error { return e.err }

func isCallerVisitError(err error) bool {
	var visit visitError
	return errors.As(err, &visit)
}

// chainVerifier carries the running chain state across a full scan from the
// start of the file. It is only meaningful when the scan begins at offset 0
// with sequence 0 — the only case where "no prior frame" (a zero previous
// hash) is a correct starting point. A verifier with no key present still
// walks epoch-4 frames structurally (to compute correct offsets) but does not
// check their MAC or chain link, matching the checksum-only treatment epochs
// 1-3 always get.
type chainVerifier struct {
	key       []byte
	hash      [32]byte
	sequence  uint64
	offset    int64
	sawFrames bool
	epoch     byte
}

func authenticatedFrameEpoch(epoch byte) bool {
	return epoch >= frameVersionLedgerIntegrity && epoch <= frameVersionDeferredAccounting
}

func (v *chainVerifier) verify() bool { return v != nil && len(v.key) == 32 }

type Log struct {
	mu             sync.Mutex
	lifecycle      sync.RWMutex
	file           *os.File
	durability     DurabilityWriter
	path           string
	sequence       uint64
	offset         int64
	status         *Status
	options        Options
	appendQueue    chan appendRequest
	closeSignal    chan struct{}
	writerDone     chan struct{}
	closed         bool
	batches        atomic.Uint64
	writtenRecords atomic.Uint64
	appendErrors   atomic.Uint64
	replicaBatch   *verifiedReplicaBatch
	// syncs and syncNanos accumulate the cost of the one durability barrier per
	// batch. Every throughput ceiling in this process is bounded by it, and its
	// cost differs by orders of magnitude between an APFS laptop and an NVMe
	// server, so a benchmark taken anywhere else is not transferable without it.
	syncs     atomic.Uint64
	syncNanos atomic.Int64
	// batchNanos is the writer's own wall clock: from the moment an append is
	// taken off the queue to the moment its batch is durable, which is the
	// interval one batch actually occupies. It is longer than the barrier —
	// collectBatch lingers for FlushInterval, and the frames still have to be
	// encoded and written — and that difference is the whole reason it is
	// measured rather than derived. Deriving a throughput ceiling from the
	// barrier alone reported this filesystem 55% faster than it is at low
	// concurrency, because the linger is idle time the ceiling still has to
	// spend.
	batchNanos atomic.Int64

	// chainKey, chainHash and chainSequence carry the epoch-4 MAC/hash-chain
	// state forward from whatever OpenWithOptions established (the verified
	// tail of history, or the zero value for a brand new log) into every
	// subsequently appended frame. chainKey is empty when the log was opened
	// without Options.ChainKey; a nil-key log can still replay, but cannot
	// Append, since every new frame this build writes is epoch 4 and epoch 4
	// requires a MAC.
	chainKey       []byte
	chainHash      [32]byte
	chainSequence  uint64
	chainOffset    int64
	chainSawFrames bool
	chainEpoch     byte

	// directory, generation, segments and the two anchors describe sealing.
	// generation is what the active file is writing; segments is the sealed
	// history in ascending order; chainAnchor and startSequence are where this
	// generation began, which a roll needs in order to record what it sealed
	// and which the next generation inherits.
	directory     string
	generation    uint64
	segments      []Segment
	chainAnchor   [32]byte
	startSequence uint64
	// plainDigest is the SHA-256 of the active generation's committed prefix,
	// carried forward as frames are appended rather than recomputed when a roll
	// needs it.
	//
	// A roll has to record the checksum of what it seals, and it has to do that
	// while holding the writer — the committed prefix is only well defined
	// under the lock. Reading the whole file there meant every append in the
	// process waited out a full pass over up to ledger.seal.max_active_bytes,
	// and since a budget reservation must be durable before any upstream call,
	// that wait is the gateway's. Hashing each batch as it commits costs the
	// same bytes spread across the writes that produced them, and leaves the
	// roll with nothing to read.
	plainDigest hash.Hash
}

type Options struct {
	QueueCapacity int
	MaxBatch      int
	FlushInterval time.Duration
	// IdleFlushInterval shortens the wait outside a returning burst.
	// Zero uses FlushInterval for all batches.
	IdleFlushInterval time.Duration
	// WrapDurability is an internal test/integration seam for deterministic
	// write and fsync fault injection. Production callers leave it nil.
	WrapDurability func(*os.File) DurabilityWriter
	// ChainKey is the 32-byte Ledger frame HMAC key (ADR 0016). It is
	// required to Append, since every event this build writes is epoch 4.
	// Read-only callers (offline inspection, best-effort tooling) may open
	// without it: epoch-4 frames are still decoded, just not authenticated —
	// the same checksum-only treatment epochs 1-3 always get.
	ChainKey []byte
	// AfterDurable runs under the log writer lock after the source bytes fsync
	// and before append callers receive success. HA uses it to allocate the
	// global replication index and fsync the ordering record. The batch labels
	// whether its caller must later wait for confirmation; the callback itself
	// must not wait on the network while holding the writer lock. Nil preserves
	// the Standalone path exactly.
	AfterDurable func(DurableBatch) (uint64, error)
	// WaitConfirmed is called by the accounting manager only after the durable
	// record has been applied to the local State, and only for the two event
	// kinds whose request path must wait for a Replica ACK. The uint64 is the
	// replication index returned by AfterDurable. Both callbacks must be set
	// together; nil preserves the Standalone path exactly.
	WaitConfirmed func(context.Context, uint64) error
	// Replica refuses semantic appends. Native frames may only enter through
	// AppendReplicated after their MAC and chain continuation are verified.
	Replica bool
	// RequireExisting is the HA Primary mode: ordinary appends and crash repair
	// remain enabled, but missing seeded directories/files are never created.
	RequireExisting bool
	// BeforeRoll proves the active generation's last frame is confirmed before
	// any structural mutation. AfterRoll records the now-durable Segment in the
	// global replication order. Both are nil in Standalone and Replica modes.
	BeforeRoll func(generation, lastSequence uint64) error
	AfterRoll  func(Segment) error
}

type DurableBatch struct {
	Generation           uint64
	FirstSequence        uint64
	LastSequence         uint64
	RequiresConfirmation bool
	Frames               []byte
}

// ChainHead reports the verified epoch-4 chain state as of the most recent
// Append (or, immediately after OpenWithOptions, as of the last frame seen
// during the initial tail scan). ok is false when no epoch-4 frame has ever
// been observed — a brand new log, or one that predates this build.
func (l *Log) ChainHead() (head Watermark, hash [32]byte, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return Watermark{Generation: l.generation, Offset: l.chainOffset, Sequence: l.chainSequence},
		l.chainHash, l.chainSawFrames
}

type DurabilityWriter interface {
	io.Writer
	Sync() error
}

// AppendStats is serialized straight into the Admin API, so the tags are part
// of that payload's contract rather than cosmetic.
type AppendStats struct {
	Batches uint64 `json:"batches"`
	Records uint64 `json:"records"`
	Errors  uint64 `json:"errors"`
	// Syncs and SyncDuration describe the durability barrier. Records/Batches is
	// the mean group-commit size, which is what separates "this host's fsync is
	// the ceiling" from "not enough concurrent appenders to coalesce" — two
	// situations with the same symptom and opposite remedies.
	Syncs uint64 `json:"syncs"`
	// Carried as a duration in Go and as seconds on the wire: a time.Duration
	// marshals to a bare nanosecond integer, which reaches an operator as an
	// unreadable 11-digit number.
	SyncDuration time.Duration `json:"-"`
	// BatchDuration over Records is the sustained record rate this writer
	// achieved, and unlike Records/Batches over SyncDuration it needs no
	// assumption about what else a batch costs.
	BatchDuration time.Duration `json:"-"`
	// MaxBatch is the coalescing ceiling this log was opened with. Reported
	// alongside the observed mean because the two together answer a question
	// neither answers alone: a mean of 1.0 against a ceiling of 128 says the
	// barrier cost is being paid per record and does not have to be.
	MaxBatch      int `json:"max_batch"`
	QueueDepth    int `json:"queue_depth"`
	QueueCapacity int `json:"queue_capacity"`
}

// SyncSeconds reports the cumulative durability barrier cost for the wire and
// for display.
func (s AppendStats) SyncSeconds() float64 { return s.SyncDuration.Seconds() }

// MarshalJSON adds the seconds form beside the counters.
func (s AppendStats) MarshalJSON() ([]byte, error) {
	type wire AppendStats
	return json.Marshal(struct {
		wire
		SyncSeconds float64 `json:"sync_seconds"`
	}{wire(s), s.SyncSeconds()})
}

type appendRequest struct {
	// Only the encoded snapshot crosses the queue. Keeping the Event as
	// well copied a large struct and retained its caller-owned pointers.
	kind    EventKind
	version byte
	payload []byte
	result  chan appendResult
	final   *appendRequest // optional adjacent RequestFinalized frame
}

type appendResult struct {
	receipt AppendReceipt
	err     error
}

// AppendReceipt binds one locally durable Ledger record to the replication
// batch that contains it. Several records may share ReplicationIndex because
// the writer group-commits them. Callers must use WaitConfirmed rather than
// interpreting a zero index themselves; zero is the Standalone receipt.
type AppendReceipt struct {
	Watermark            Watermark
	ReplicationIndex     uint64
	RequiresConfirmation bool
}

func Open(path string, status *Status) (*Log, error) {
	return OpenWithOptions(path, status, Options{})
}

// Inspect verifies the existing committed WAL prefix without creating,
// truncating, syncing, or otherwise repairing the file.
func Inspect(path string) (Watermark, bool, error) {
	return InspectReplay(path, nil)
}

// InspectReplay verifies and visits the committed WAL prefix without opening
// it for writes or repairing a partial tail.
//
// "The WAL" is every generation, not the file currently being appended to. The
// offline commands built on this — doctor's state rebuild, `usage export`'s
// aggregate — reconstruct accounting from what they read, so reading only the
// active generation would not report an error; it would report a smaller
// ledger, which is the shape of failure that gets believed.
func InspectReplay(path string, visit func(Record) error) (Watermark, bool, error) {
	directory := filepath.Dir(path)
	segments, _, err := resolveSegments(directory)
	if err != nil {
		return Watermark{}, false, err
	}
	if err := checkSegmentsPresent(directory, segments); err != nil {
		return Watermark{}, false, err
	}
	var sequence uint64
	for _, segment := range segments {
		reader, err := openSegment(directory, segment)
		if err != nil {
			return Watermark{}, false, err
		}
		head, partial, err := scan(reader, segment.Generation, 0, sequence, visit, nil)
		closeErr := reader.Close()
		if err := errors.Join(err, closeErr); err != nil {
			return Watermark{}, false, err
		}
		// A sealed generation is immutable, so a short read is damage rather
		// than a torn tail an open would repair.
		if partial || head.Offset != segment.Length || head.Sequence != segment.LastSequence {
			return Watermark{}, false, fmt.Errorf("%w: sealed generation %d ends at %d/%d, manifest says %d/%d",
				ErrCorrupt, segment.Generation, head.Offset, head.Sequence,
				segment.Length, segment.LastSequence)
		}
		sequence = head.Sequence
	}
	file, err := os.Open(path)
	if err != nil {
		return Watermark{}, false, err
	}
	defer file.Close()
	return scan(file, activeGeneration(segments), 0, sequence, visit, nil)
}

// ChainReport summarizes epoch-4 MAC/chain verification of the committed WAL
// prefix: three states, matching ADR 0016 — Authenticated frames (epoch 4,
// MAC and chain link verified), ChecksumOnly frames (epoch 1-3, or any frame
// read without a key: CRC32 checked, nothing cryptographic), and whether the
// scan reached the end cleanly.
type ChainReport struct {
	Authenticated uint64
	ChecksumOnly  uint64
	// SealedGenerations and SealedAuthenticated describe the history that no
	// longer lives in the active file. Reporting only the active file would let
	// this command answer a smaller question after every roll while still
	// printing a pass.
	SealedGenerations   uint64 `json:",omitempty"`
	SealedAuthenticated uint64 `json:",omitempty"`
	Head                Watermark
	ChainSequence       uint64
	ChainOffset         int64
	ChainHash           [32]byte
	ChainVerified       bool
}

// HoldsFrames reports whether the log contains anything a chain could have
// covered. A report with everything at zero describes a directory that was
// initialized and never written to, which is the one case where an
// unauthenticated chain is the honest answer rather than a missing one.
//
// It answers for the report it is given, not for the log: VerifyChain fills in
// the active generation only, and the sealed counts are added by the caller
// that also ran VerifySegments (internal/app.VerifyLedger, internal/app's
// doctor). Asking a bare VerifyChain report about a sealed-only log therefore
// answers false, so call it on a report that has both halves.
func (r ChainReport) HoldsFrames() bool {
	return r.Authenticated > 0 || r.ChecksumOnly > 0 ||
		r.SealedAuthenticated > 0 || r.SealedGenerations > 0 ||
		r.ChainSequence > 0 || r.Head.Sequence > 0 || r.Head.Offset > 0
}

// VerifyChain walks the active generation and authenticates every epoch-4 frame
// in it against key. Unlike Inspect/InspectReplay (used on the hot startup path
// without redoing work OpenWithOptions already did), this is for offline
// tooling — the verify CLI/doctor path — that wants a dedicated, on-demand deep
// check.
//
// The active generation, not the whole history: once a log has sealed anything,
// the frames before the last roll live in files this does not open, and it
// seeds itself from the manifest's record of where they left the chain.
// VerifySegments is the other half, and a caller that means "verify the ledger"
// needs both — which is why the report has somewhere to put the sealed counts.
func VerifyChain(path string, key []byte) (ChainReport, bool, error) {
	segments, _, err := resolveSegments(filepath.Dir(path))
	if err != nil {
		return ChainReport{}, false, err
	}
	anchor, sealedSequence, sealedEpoch, err := sealedTail(segments)
	if err != nil {
		return ChainReport{}, false, err
	}
	file, err := os.Open(path)
	if err != nil {
		return ChainReport{}, false, err
	}
	defer file.Close()
	// The active file's first frame links to the last sealed generation's chain
	// head, not to the zero hash. Verifying it against zero would report
	// tampering on every sealed instance, which is the failure mode a chain
	// check must not have.
	verifier := &chainVerifier{
		key: key, hash: anchor, sequence: sealedSequence, sawFrames: len(segments) > 0, epoch: sealedEpoch,
	}
	var report ChainReport
	watermark, partial, err := scan(file, activeGeneration(segments), 0, sealedSequence, func(record Record) error {
		if authenticatedFrameEpoch(record.Epoch) && verifier.verify() {
			report.Authenticated++
		} else {
			report.ChecksumOnly++
		}
		return nil
	}, verifier)
	if err != nil {
		return ChainReport{}, false, err
	}
	report.Head = watermark
	report.ChainSequence, report.ChainOffset, report.ChainHash, report.ChainVerified =
		verifier.sequence, verifier.offset, verifier.hash, verifier.sawFrames
	return report, partial, nil
}

func OpenWithOptions(path string, status *Status, options Options) (*Log, error) {
	if status == nil {
		status = NewStatus()
	}
	if options.QueueCapacity <= 0 {
		options.QueueCapacity = 1024
	}
	if options.MaxBatch <= 0 {
		options.MaxBatch = 64
	}
	if options.MaxBatch > options.QueueCapacity {
		options.MaxBatch = options.QueueCapacity
	}
	if options.FlushInterval < 0 {
		return nil, errors.New("ledger flush interval cannot be negative")
	}
	if len(options.ChainKey) != 0 && len(options.ChainKey) != 32 {
		return nil, errors.New("ledger chain key must be 32 bytes")
	}
	if (options.AfterDurable == nil) != (options.WaitConfirmed == nil) {
		return nil, errors.New("ledger replication durability and confirmation callbacks must be configured together")
	}
	if (options.BeforeRoll == nil) != (options.AfterRoll == nil) {
		return nil, errors.New("ledger replication roll callbacks must be configured together")
	}
	if options.Replica && (options.AfterDurable != nil || options.BeforeRoll != nil) {
		return nil, errors.New("replica ledger cannot install Primary replication callbacks")
	}
	directory := filepath.Dir(path)
	// Before the file is read: finish or abandon a roll that a crash caught
	// mid-flight, so the chain the scan below verifies is the one the manifest
	// claims. Doing it after would verify the active file against the wrong
	// anchor and report tampering.
	var segments []Segment
	var err error
	if options.Replica {
		var pending bool
		segments, pending, err = resolveSegments(directory)
		if err == nil && pending {
			err = errors.New("replica ledger has an interrupted Roll that must be reconciled against ordering")
		}
	} else {
		if options.RequireExisting {
			if info, statErr := os.Stat(directory); statErr != nil || !info.IsDir() {
				if statErr == nil {
					statErr = errors.New("ledger path is not a directory")
				}
				return nil, fmt.Errorf("open seeded ledger directory: %w", statErr)
			}
		} else {
			if err := os.MkdirAll(directory, 0o700); err != nil {
				return nil, fmt.Errorf("create ledger directory: %w", err)
			}
		}
		segments, err = repairSegments(directory)
	}
	if err != nil {
		status.RequireRecovery()
		return nil, err
	}
	// Fail-closed on a history that is no longer all there. Starting with a
	// shorter archive than the manifest claims would rebuild balances from part
	// of the ledger and report nothing wrong.
	if err := checkSegmentsPresent(directory, segments); err != nil {
		status.RequireRecovery()
		return nil, err
	}
	anchor, sealedSequence, sealedEpoch, err := sealedTail(segments)
	if err != nil {
		status.RequireRecovery()
		return nil, err
	}
	generation := activeGeneration(segments)
	flags := os.O_RDWR
	if !options.Replica && !options.RequireExisting {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		status.MarkUnavailable()
		return nil, fmt.Errorf("open ledger: %w", err)
	}
	// The active file's first frame links to the chain head of the last sealed
	// generation, so the verifier is seeded there rather than at zero. A
	// directory that has never been sealed seeds at zero, which is what every
	// log did before sealing existed.
	verifier := &chainVerifier{key: options.ChainKey, hash: anchor, sequence: sealedSequence, epoch: sealedEpoch}
	last, partial, err := scan(file, generation, 0, sealedSequence, nil, verifier)
	if err != nil {
		file.Close()
		status.RequireRecovery()
		return nil, err
	}
	if partial {
		if options.Replica {
			file.Close()
			status.RequireRecovery()
			return nil, fmt.Errorf("%w: replica Ledger has a partial tail that must be reconciled against ordering", ErrCorrupt)
		}
		if err := file.Truncate(last.Offset); err != nil {
			file.Close()
			status.RequireRecovery()
			return nil, fmt.Errorf("truncate partial ledger tail: %w", err)
		}
		if err := file.Sync(); err != nil {
			file.Close()
			status.RequireRecovery()
			return nil, fmt.Errorf("sync repaired ledger tail: %w", err)
		}
	}
	if _, err := file.Seek(last.Offset, io.SeekStart); err != nil {
		file.Close()
		return nil, fmt.Errorf("seek ledger end: %w", err)
	}
	// Seed the rolling checksum from what is already on disk. This is the one
	// full pass over the active generation, and it happens on a path that has
	// just read every one of those bytes anyway; every roll afterwards reads
	// none of them.
	plainDigest, err := digestFilePrefix(path, last.Offset)
	if err != nil {
		file.Close()
		status.RequireRecovery()
		return nil, err
	}
	log := &Log{
		file:           file,
		durability:     file,
		path:           path,
		sequence:       last.Sequence,
		offset:         last.Offset,
		status:         status,
		options:        options,
		appendQueue:    make(chan appendRequest, options.QueueCapacity),
		closeSignal:    make(chan struct{}),
		writerDone:     make(chan struct{}),
		chainKey:       append([]byte(nil), options.ChainKey...),
		chainHash:      verifier.hash,
		chainSequence:  verifier.sequence,
		chainOffset:    verifier.offset,
		chainSawFrames: verifier.sawFrames || len(segments) > 0,
		chainEpoch:     verifier.epoch,
		directory:      directory,
		generation:     generation,
		segments:       segments,
		chainAnchor:    anchor,
		startSequence:  sealedSequence,
		plainDigest:    plainDigest,
	}
	if options.WrapDurability != nil {
		log.durability = options.WrapDurability(file)
		if log.durability == nil {
			file.Close()
			return nil, errors.New("ledger durability wrapper returned nil")
		}
	}
	go log.writerLoop()
	return log, nil
}

func (l *Log) Append(ctx context.Context, event Event) (Watermark, error) {
	receipt, err := l.AppendWithReceipt(ctx, event)
	return receipt.Watermark, err
}

// AppendWithReceipt returns after local durability and ordering persistence.
// It deliberately does not wait for a network ACK: the accounting manager
// must first apply the event to local State, then call WaitConfirmed.
func (l *Log) AppendWithReceipt(ctx context.Context, event Event) (AppendReceipt, error) {
	request, err := l.prepareAppend(ctx, event)
	if err != nil {
		return AppendReceipt{}, err
	}
	if err := l.enqueue(ctx, request); err != nil {
		return AppendReceipt{}, err
	}
	// Once accepted, wait for the durability result even if the caller is
	// canceled: returning early would make an eventually committed event look
	// uncommitted to its caller.
	result := <-request.result
	return result.receipt, result.err
}

// CanGroupSettlement excludes strict durability and replicated ordering.
func (l *Log) CanGroupSettlement() bool {
	return l.options.MaxBatch >= 2 && !l.options.Replica && l.options.AfterDurable == nil
}

// AppendSettlementAndFinalization admits both terminal events together.
// They remain two separately authenticated records. A torn tail may retain
// just the settlement, never the finalization without its settlement.
func (l *Log) AppendSettlementAndFinalization(ctx context.Context, settled, final Event) (Watermark, Watermark, error) {
	if !l.CanGroupSettlement() || settled.Kind != EventAttemptSettled || settled.CompleteResourceRequest || settled.ProviderResourceID != "" ||
		final.Kind != EventRequestFinalized || settled.RequestID != final.RequestID || settled.ProjectID != final.ProjectID ||
		settled.EventID == final.EventID || settled.KeyID != final.KeyID || settled.WorkUnitID != final.WorkUnitID || settled.RunID != final.RunID ||
		settled.PeriodID != final.PeriodID || settled.PeriodTimezoneVersion != final.PeriodTimezoneVersion {
		return Watermark{}, Watermark{}, errors.New("invalid terminal accounting pair")
	}
	a, err := l.prepareAppend(ctx, settled)
	if err != nil {
		return Watermark{}, Watermark{}, err
	}
	b, err := l.prepareAppend(ctx, final)
	if err != nil {
		return Watermark{}, Watermark{}, err
	}
	a.final = &b
	if err := l.enqueue(ctx, a); err != nil {
		return Watermark{}, Watermark{}, err
	}
	first, last := <-a.result, <-b.result
	return first.receipt.Watermark, last.receipt.Watermark, first.err
}

func (l *Log) prepareAppend(ctx context.Context, event Event) (appendRequest, error) {
	if l.options.Replica {
		return appendRequest{}, errors.New("ledger is replica-owned and refuses local append")
	}
	if err := event.validateForAppend(); err != nil {
		return appendRequest{}, err
	}
	if err := ctx.Err(); err != nil {
		return appendRequest{}, err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return appendRequest{}, fmt.Errorf("encode ledger event: %w", err)
	}
	if len(payload) > maxPayloadSize {
		return appendRequest{}, fmt.Errorf("ledger payload exceeds %d bytes", maxPayloadSize)
	}

	if l.status.Load() != AccountingHealthy {
		return appendRequest{}, errors.New("accounting is not healthy")
	}

	return appendRequest{
		kind: event.Kind, version: eventFrameVersion(event), payload: payload, result: make(chan appendResult, 1),
	}, nil
}

func (l *Log) enqueue(ctx context.Context, request appendRequest) error {
	l.lifecycle.RLock()
	defer l.lifecycle.RUnlock()
	if l.closed {
		return errors.New("ledger is closed")
	}
	select {
	case l.appendQueue <- request:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-l.closeSignal:
		return errors.New("ledger is closed")
	}
}

// WaitConfirmed enforces the request-path ACK rule represented by a receipt.
// Standalone and ordinary events return immediately.
func (l *Log) WaitConfirmed(ctx context.Context, receipt AppendReceipt) error {
	if !receipt.RequiresConfirmation || l.options.WaitConfirmed == nil {
		return nil
	}
	if receipt.ReplicationIndex == 0 {
		return errors.New("ledger confirmation receipt has no replication index")
	}
	return l.options.WaitConfirmed(ctx, receipt.ReplicationIndex)
}

func (l *Log) Replay(from Watermark, visit func(Record) error) (Watermark, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return Watermark{}, errors.New("ledger is closed")
	}
	if from.Generation > l.generation {
		return Watermark{}, fmt.Errorf("unsupported ledger generation %d", from.Generation)
	}
	// A replay is one walk over several files. Sealed generations are read in
	// order and then the active one, and because a roll never moves a live byte
	// each generation's offsets still mean what they meant when the watermark
	// that names them was written.
	sequence := from.Sequence
	started := from.Generation == 0
	fail := func(err error) (Watermark, error) {
		// Only the log's own integrity condemns the log. visit is a caller
		// callback replaying into a derived read model, and its failures —
		// above all a canceled request context — say nothing about the WAL.
		// Letting those latch the accounting status would let a derivative
		// take down the authority it is derived from, which is exactly what
		// the ledger is not allowed to permit.
		if !isCallerVisitError(err) {
			l.status.RequireRecovery()
		}
		return Watermark{}, err
	}
	for _, segment := range l.segments {
		if !started {
			if segment.Generation != from.Generation {
				continue
			}
			started = true
		}
		offset := int64(0)
		if segment.Generation == from.Generation {
			offset = from.Offset
		}
		if offset >= segment.Length {
			sequence = max(sequence, segment.LastSequence)
			continue
		}
		reader, err := openSegment(l.directory, segment)
		if err != nil {
			return fail(err)
		}
		// Authenticate what is being replayed, not just its CRCs. Open checks
		// sealed generations for presence and size only — deliberately, since
		// re-reading them every start is the cost sealing exists to remove —
		// so this is the moment those bytes are examined, and it is also the
		// only moment they can affect a balance. A frame edited in a sealed
		// file, with its CRC recomputed, would otherwise replay into
		// accounting with nothing to object.
		//
		// It costs the MAC over bytes already being read. The verifier is
		// seeded from the manifest's recorded chain head for the generation,
		// and the scan's own end state is checked against it below, so a
		// manifest edited to match a tampered file fails on the frames.
		verifier := l.sealedVerifier(segment, offset)
		head, partial, err := scan(reader, segment.Generation, offset, sequence, visit, verifier)
		closeErr := reader.Close()
		if err != nil {
			return fail(err)
		}
		if closeErr != nil {
			return fail(closeErr)
		}
		// A sealed generation is immutable, so a short read is damage rather
		// than the torn tail of an in-flight append.
		if partial || head.Offset != segment.Length || head.Sequence != segment.LastSequence {
			return fail(fmt.Errorf("%w: sealed generation %d ends at %d/%d, manifest says %d/%d",
				ErrCorrupt, segment.Generation, head.Offset, head.Sequence,
				segment.Length, segment.LastSequence))
		}
		if verifier.verify() {
			end, err := decodeChainHash(segment.EndHash)
			if err != nil {
				return fail(err)
			}
			if verifier.hash != end {
				return fail(fmt.Errorf("%w: sealed generation %d does not end at its recorded chain head",
					ErrTampered, segment.Generation))
			}
		}
		sequence = head.Sequence
	}
	if !started && from.Generation != l.generation {
		return Watermark{}, fmt.Errorf("unknown ledger generation %d", from.Generation)
	}
	offset := int64(0)
	if from.Generation == l.generation {
		offset = from.Offset
	}
	head, partial, err := scan(l.file, l.generation, offset, sequence, visit, nil)
	if err != nil {
		return fail(err)
	}
	if partial {
		return Watermark{}, errors.New("ledger has a partial tail while open")
	}
	return head, nil
}

// sealedVerifier is the chain verifier for one sealed generation, or nil when
// the frames cannot be authenticated from where the scan starts.
//
// Two cases return nil. Without a chain key the log is a read-only reader —
// offline tooling — and has nothing to verify with. Resuming inside a
// generation means the chain state at that offset is not recoverable from the
// manifest, which records the generation's ends and not its middle; the frames
// before the resume point were authenticated when whatever wrote the watermark
// replayed them, and every later generation is entered at zero and verified in
// full.
func (l *Log) sealedVerifier(segment Segment, offset int64) *chainVerifier {
	if len(l.chainKey) != 32 || offset != 0 {
		return nil
	}
	start, err := decodeChainHash(segment.StartHash)
	if err != nil {
		return nil
	}
	return &chainVerifier{
		key: l.chainKey, hash: start, sequence: segment.FirstSequence - 1,
		epoch: l.segmentStartEpoch(segment.Generation),
	}
}

func (l *Log) segmentStartEpoch(generation uint64) byte {
	for index, segment := range l.segments {
		if segment.Generation != generation {
			continue
		}
		if index == 0 {
			return 0
		}
		return segmentEndEpoch(l.segments[index-1])
	}
	return 0
}

// Snapshot copies exactly the committed prefix while holding the writer lock.
// Appends may queue concurrently, but no frame after the returned watermark can
// enter the snapshot file.
func (l *Log) Snapshot(path string) (Watermark, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Watermark{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return Watermark{}, errors.New("ledger is closed")
	}
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Watermark{}, fmt.Errorf("create ledger snapshot: %w", err)
	}
	complete := false
	defer func() {
		output.Close()
		if !complete {
			os.Remove(path)
		}
	}()
	if _, err := io.CopyN(output, io.NewSectionReader(l.file, 0, l.offset), l.offset); err != nil {
		return Watermark{}, fmt.Errorf("copy ledger snapshot: %w", err)
	}
	if err := output.Sync(); err != nil {
		return Watermark{}, fmt.Errorf("sync ledger snapshot: %w", err)
	}
	if err := output.Close(); err != nil {
		return Watermark{}, fmt.Errorf("close ledger snapshot: %w", err)
	}
	complete = true
	return Watermark{Generation: l.generation, Offset: l.offset, Sequence: l.sequence}, nil
}

func (l *Log) Close() error {
	l.lifecycle.Lock()
	if !l.closed {
		l.closed = true
		close(l.closeSignal)
	}
	l.lifecycle.Unlock()
	<-l.writerDone
	l.mu.Lock()
	defer l.mu.Unlock()
	l.replicaBatch = nil
	clear(l.chainKey)
	l.chainKey = nil
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

// Status exposes the accounting health this log already reports into. A caller
// whose own state machine has failed can put the shared signal into the same
// state instead of keeping a second, invisible one beside it.
func (l *Log) Status() *Status {
	return l.status
}

func (l *Log) Stats() AppendStats {
	return AppendStats{
		Batches: l.batches.Load(), Records: l.writtenRecords.Load(),
		Errors: l.appendErrors.Load(),
		Syncs:  l.syncs.Load(), SyncDuration: time.Duration(l.syncNanos.Load()),
		BatchDuration: time.Duration(l.batchNanos.Load()),
		MaxBatch:      l.options.MaxBatch,
		QueueDepth:    len(l.appendQueue),
		QueueCapacity: cap(l.appendQueue),
	}
}

func (l *Log) writerLoop() {
	defer close(l.writerDone)
	// One writer owns the scratch space. Drop payloads and result channels
	// before going idle, including after a failed write.
	scratch := make([]appendRequest, l.options.MaxBatch)
	var hint batchHint
	flush := func(first appendRequest) {
		for first.result != nil {
			started := time.Now()
			batch, carry := l.collectBatch(scratch, first, hint)
			l.writeBatch(batch, started)
			// Replication still orders and confirms each batch separately.
			// Hints only affect scheduling within the configured ceiling.
			// They never combine terminal records.
			if l.options.FlushInterval > 0 && l.options.MaxBatch > 1 {
				hint = followupHint(batch, l.options.IdleFlushInterval > 0)
			}
			clear(batch)
			first = carry
		}
	}
	for {
		select {
		case first := <-l.appendQueue:
			// Timed from here, not from inside writeBatch: collectBatch's linger
			// is part of what a batch costs, and leaving it out is what made the
			// derived ceiling optimistic.
			flush(first)
		case <-l.closeSignal:
			for {
				select {
				case request := <-l.appendQueue:
					flush(request)
				default:
					return
				}
			}
		}
	}
}

// A homogeneous commit often wakes a whole group for the next phase.
// Once that many follow-ups arrive, drain what is already queued without
// waiting out the timer. This is only a scheduling hint: no request has
// to return and unrelated arrivals may still share the batch.
type batchHint struct {
	kind  EventKind
	count int
}

const burstThreshold = 16

func followupHint(batch []appendRequest, predictAdmissions bool) batchHint {
	kind := batch[0].kind
	for _, item := range batch[1:] {
		if item.kind != kind {
			return batchHint{}
		}
	}
	switch kind {
	case EventRequestAccepted:
		return batchHint{EventReservationCreated, len(batch)}
	case EventReservationCreated:
		return batchHint{EventAttemptStarted, len(batch)}
	case EventAttemptStarted:
		return batchHint{EventAttemptSettled, len(batch)}
	case EventAttemptSettled:
		return batchHint{EventRequestFinalized, len(batch)}
	case EventRequestFinalized:
		// Busy clients often return together after a completed wave.
		if predictAdmissions && len(batch) >= burstThreshold {
			return batchHint{EventRequestAccepted, len(batch)}
		}
		return batchHint{}
	default:
		return batchHint{}
	}
}

// A terminal pair counts as two frames against MaxBatch. If one slot
// remains, carry the whole pair into the next batch ahead of the queue.
// The writer drains that carry even when Close races this read.
func (l *Log) collectBatch(scratch []appendRequest, first appendRequest, hint batchHint) ([]appendRequest, appendRequest) {
	batch := scratch[:0]
	var timeout <-chan time.Time
	var timer *time.Timer
	var deadline time.Time
	if l.options.FlushInterval > 0 {
		window := l.options.FlushInterval
		if idle := l.options.IdleFlushInterval; idle > 0 && idle < window {
			deadline = time.Now().Add(window)
			window = idle
		}
		timer = time.NewTimer(window)
		defer timer.Stop()
		timeout = timer.C
	}
	for {
		if first.final != nil && len(batch)+2 > l.options.MaxBatch {
			return batch, first
		}
		batch = append(batch, first)
		if first.final != nil {
			batch = append(batch, *first.final)
		}
		if len(batch) == l.options.MaxBatch {
			break
		}
		if first.kind != hint.kind || first.final != nil {
			hint = batchHint{}
		}
		// A returning group needs two matching arrivals. A cold or mixed
		// batch must demonstrate a burst on its own. Otherwise one split
		// can disable coalescing for all subsequent phases under load.
		if !deadline.IsZero() && (len(batch) == 2 && hint.count >= burstThreshold || len(batch) >= burstThreshold) {
			timer.Reset(time.Until(deadline))
			deadline = time.Time{}
		}
		if hint.count > 0 && len(batch) >= hint.count {
			timeout = nil
		}
		// A descheduled writer may wake up to both a fired timer and
		// queued work. Drain available requests first, up to MaxBatch.
		select {
		case first = <-l.appendQueue:
			continue
		default:
		}
		if timeout == nil {
			return batch, appendRequest{}
		}
		select {
		case first = <-l.appendQueue:
		case <-timeout:
			return batch, appendRequest{}
		case <-l.closeSignal:
			return batch, appendRequest{}
		}
	}
	return batch, appendRequest{}
}

func (kind EventKind) requiresConfirmation() bool {
	return kind == EventReservationCreated || kind == EventAttemptStarted
}

func (l *Log) writeBatch(batch []appendRequest, started time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var syncDuration time.Duration
	var syncAttempted bool
	finish := func(watermarks []Watermark, replicationIndex uint64, err error) {
		// Publish the containing duration first. Stats reads sync duration
		// before batch duration, so it can never see the barrier alone.
		// Complete both updates before waking any append caller.
		l.batchNanos.Add(int64(time.Since(started)))
		if syncAttempted {
			l.syncNanos.Add(int64(syncDuration))
			l.syncs.Add(1)
		}
		respondBatchWithReplication(batch, watermarks, replicationIndex, err)
	}
	if l.file == nil {
		finish(nil, 0, errors.New("ledger is closed"))
		return
	}
	if l.status.Load() != AccountingHealthy {
		finish(nil, 0, errors.New("accounting is not healthy"))
		return
	}
	if len(l.chainKey) != 32 {
		finish(nil, 0, errors.New("ledger requires a chain key to append authenticated frames"))
		return
	}
	sequence := l.sequence
	offset := l.offset
	previousHash := l.chainHash
	watermarks := make([]Watermark, len(batch))
	requiresConfirmation := false
	// One fresh allocation for the whole batch. Each frame owns its
	// exact range and the replication hook can retain the finished bytes.
	total := 0
	for _, request := range batch {
		size := chainHeaderSize + len(request.payload)
		if total > int(^uint(0)>>1)-size {
			finish(nil, 0, errors.New("ledger batch exceeds addressable memory"))
			return
		}
		total += size
	}
	encoded := make([]byte, total)
	tail := encoded
	mac := hmac.New(sha256.New, l.chainKey)
	for index, request := range batch {
		if request.kind.requiresConfirmation() {
			requiresConfirmation = true
		}
		sequence++
		size := chainHeaderSize + len(request.payload)
		frame := tail[:size:size]
		tail = tail[size:]
		previousHash = fillChainFrame(frame, mac, request.version, sequence, request.kind, request.payload, previousHash)
		offset += int64(len(frame))
		watermarks[index] = Watermark{Generation: l.generation, Offset: offset, Sequence: sequence}
	}
	// Position the write at the committed tail the log tracks, never at
	// wherever the shared descriptor's cursor happens to sit. Replay scans
	// this same descriptor, and a scan that stopped early — a canceled visit,
	// a corrupt frame — leaves the cursor mid-file; a write that trusted it
	// would land inside already-durable frames and silently overwrite them.
	if _, err := l.file.Seek(l.offset, io.SeekStart); err != nil {
		l.status.MarkUnavailable()
		l.appendErrors.Add(uint64(len(batch)))
		finish(nil, 0, fmt.Errorf("seek ledger tail: %w", err))
		return
	}
	if err := writeFull(l.durability, encoded); err != nil {
		l.status.MarkUnavailable()
		l.appendErrors.Add(uint64(len(batch)))
		finish(nil, 0, fmt.Errorf("append ledger: %w", err))
		return
	}
	// Timed on both paths: a failing fsync is usually a slow one first, and a
	// sum that silently excluded failures would understate exactly the incident
	// an operator is trying to see.
	syncStarted := time.Now()
	syncErr := l.durability.Sync()
	syncDuration = time.Since(syncStarted)
	syncAttempted = true
	if syncErr != nil {
		l.status.MarkUnavailable()
		l.appendErrors.Add(uint64(len(batch)))
		finish(nil, 0, fmt.Errorf("sync ledger: %w", syncErr))
		return
	}
	// Past the barrier: these bytes are committed, so they join the generation's
	// running checksum here and nowhere else. Hashing before the sync would
	// fold in a write that may not have survived.
	l.plainDigest.Write(encoded)
	l.sequence = sequence
	l.offset = offset
	l.chainHash = previousHash
	l.chainSequence = sequence
	l.chainOffset = offset
	l.chainSawFrames = true
	l.chainEpoch = frameVersionDeferredAccounting
	l.batches.Add(1)
	l.writtenRecords.Add(uint64(len(batch)))
	replicationIndex := uint64(0)
	if l.options.AfterDurable != nil {
		var err error
		replicationIndex, err = l.options.AfterDurable(DurableBatch{
			Generation: l.generation, FirstSequence: watermarks[0].Sequence,
			LastSequence:         watermarks[len(watermarks)-1].Sequence,
			RequiresConfirmation: requiresConfirmation,
			Frames:               encoded,
		})
		if err != nil {
			l.status.MarkUnavailable()
			l.appendErrors.Add(uint64(len(batch)))
			finish(nil, 0, fmt.Errorf("record durable ledger batch for replication: %w", err))
			return
		}
		if replicationIndex == 0 {
			l.status.MarkUnavailable()
			l.appendErrors.Add(uint64(len(batch)))
			finish(nil, 0, errors.New("record durable ledger batch for replication: callback returned index zero"))
			return
		}
	}
	finish(watermarks, replicationIndex, nil)
}

func respondBatchWithReplication(batch []appendRequest, watermarks []Watermark, replicationIndex uint64, err error) {
	for index, request := range batch {
		var watermark Watermark
		if index < len(watermarks) {
			watermark = watermarks[index]
		}
		request.result <- appendResult{receipt: AppendReceipt{
			Watermark: watermark, ReplicationIndex: replicationIndex,
			RequiresConfirmation: request.kind.requiresConfirmation(),
		}, err: err}
	}
}

func encodeFrame(sequence uint64, kind EventKind, payload []byte) []byte {
	return encodeFrameVersion(frameVersionLegacy, sequence, kind, payload)
}

// Every event this build writes uses the same authenticated epoch.
func eventFrameVersion(Event) byte {
	return frameVersionDeferredAccounting
}

func encodeFrameVersion(version byte, sequence uint64, kind EventKind, payload []byte) []byte {
	frame := make([]byte, frameHeaderSize+len(payload))
	copy(frame[:4], frameMagic)
	frame[4] = version
	frame[5] = byte(kind)
	binary.BigEndian.PutUint64(frame[8:16], sequence)
	binary.BigEndian.PutUint32(frame[16:20], uint32(len(payload)))
	copy(frame[frameHeaderSize:], payload)
	checksum := crc32.NewIEEE()
	checksum.Write(frame[4:20])
	checksum.Write(payload)
	binary.BigEndian.PutUint32(frame[20:24], checksum.Sum32())
	return frame
}

// encodeChainFrame builds an epoch-4 frame: the original 24-byte header
// (magic/version/kind/sequence/payload-length/CRC32, CRC32 covering
// header[4:20]||payload exactly as every other epoch), followed by the
// previous frame's chain hash and this frame's MAC, followed by the payload.
// MAC = HMAC-SHA256(key, header[0:24] || previousHash || payload) — computed
// after the CRC field is filled, so the MAC also authenticates the CRC.
// nextHash = SHA256(MAC), becoming the next frame's previousHash: hashing the
// MAC alone (not the whole frame) is cheaper and does not require re-reading
// the payload to extend the chain.
func encodeChainFrame(key []byte, sequence uint64, kind EventKind, payload []byte, previousHash [32]byte) ([]byte, [32]byte) {
	return encodeChainFrameVersion(frameVersionLedgerIntegrity, key, sequence, kind, payload, previousHash)
}

func encodeChainFrameVersion(version byte, key []byte, sequence uint64, kind EventKind, payload []byte, previousHash [32]byte) ([]byte, [32]byte) {
	frame := make([]byte, chainHeaderSize+len(payload))
	return frame, fillChainFrame(frame, hmac.New(sha256.New, key), version, sequence, kind, payload, previousHash)
}

// fillChainFrame writes into a fresh zeroed frame, including the reserved
// zero bytes at offsets 6 and 7. The MAC is reset for every record.
func fillChainFrame(frame []byte, mac hash.Hash, version byte, sequence uint64, kind EventKind, payload []byte, previousHash [32]byte) [32]byte {
	copy(frame[:4], frameMagic)
	frame[4] = version
	frame[5] = byte(kind)
	binary.BigEndian.PutUint64(frame[8:16], sequence)
	binary.BigEndian.PutUint32(frame[16:20], uint32(len(payload)))
	copy(frame[chainHeaderSize:], payload)
	checksum := crc32.Update(crc32.ChecksumIEEE(frame[4:20]), crc32.IEEETable, payload)
	binary.BigEndian.PutUint32(frame[20:24], checksum)
	const macStart = frameHeaderSize + chainPreviousHashSize
	copy(frame[frameHeaderSize:macStart], previousHash[:])
	mac.Reset()
	mac.Write(frame[:macStart])
	mac.Write(payload)
	sum := mac.Sum(frame[macStart:macStart:chainHeaderSize])
	// Sum normally appends in place, but the hash.Hash contract also
	// permits returning a new backing array.
	copy(frame[macStart:chainHeaderSize], sum)
	return sha256.Sum256(sum)
}

func scan(file io.ReadSeeker, generation uint64, fromOffset int64, initialSequence uint64, visit func(Record) error, verifier *chainVerifier) (Watermark, bool, error) {
	return scanFrom(file, generation, fromOffset, fromOffset, initialSequence, visit, verifier)
}

func scanFrom(file io.ReadSeeker, generation uint64, sourceOffset, logicalOffset int64, initialSequence uint64, visit func(Record) error, verifier *chainVerifier) (Watermark, bool, error) {
	if sourceOffset < 0 || logicalOffset < 0 {
		return Watermark{}, false, errors.New("ledger offset cannot be negative")
	}
	if _, err := file.Seek(sourceOffset, io.SeekStart); err != nil {
		return Watermark{}, false, err
	}
	offset := logicalOffset
	lastSequence := initialSequence
	// Once a frame has been written at the authenticated epoch, no later frame
	// may fall below it. Epoch 4 is the first that carries a MAC, so
	// re-encoding one as epoch 3 — drop the chain tail, flip the version byte,
	// recompute the keyless CRC32 — would otherwise strip authentication off
	// history without needing the chain key at all, and appending a hand-built
	// legacy frame after the chain would forge an event the verifier walks
	// straight past. The check deliberately does not depend on the verifier:
	// it must hold for keyless readers too.
	//
	// It says nothing about epochs 1-3 relative to each other. Before ADR 0016
	// the epoch was chosen per event by its shape rather than by the build, so
	// a real pre-upgrade log interleaves them — an accounting event carrying a
	// lease mode wrote epoch 2 while the plain event beside it wrote epoch 1.
	// Requiring a non-decreasing epoch across the whole file would reject
	// exactly the histories that predate the guarantee.
	highestAuthenticatedEpoch := byte(0)
	if verifier != nil {
		highestAuthenticatedEpoch = verifier.epoch
	}
	for {
		header := make([]byte, frameHeaderSize)
		n, err := io.ReadFull(file, header)
		if errors.Is(err, io.EOF) && n == 0 {
			return Watermark{Generation: generation, Offset: offset, Sequence: lastSequence}, false, nil
		}
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return Watermark{Generation: generation, Offset: offset, Sequence: lastSequence}, true, nil
		}
		if err != nil {
			return Watermark{}, false, err
		}
		if string(header[:4]) != frameMagic {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: invalid frame header", ErrCorrupt, offset)
		}
		epoch := header[4]
		if epoch != frameVersionLegacy && epoch != frameVersionCurrent && epoch != frameVersionPeriod && !authenticatedFrameEpoch(epoch) {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: frame epoch %d", ErrUnsupportedVersion, offset, epoch)
		}
		if highestAuthenticatedEpoch > 0 && !authenticatedFrameEpoch(epoch) {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: frame epoch %d follows an authenticated frame", ErrTampered, offset, epoch)
		}
		if epoch < highestAuthenticatedEpoch {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: frame epoch %d follows authenticated epoch %d", ErrTampered, offset, epoch, highestAuthenticatedEpoch)
		}
		if authenticatedFrameEpoch(epoch) && epoch > highestAuthenticatedEpoch {
			highestAuthenticatedEpoch = epoch
			if verifier != nil {
				verifier.epoch = epoch
			}
		}
		kind := EventKind(header[5])
		if !kind.Valid() || epoch < frameVersionRunAttribution && kind > EventRequestFinalized {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: event kind %d is not supported by epoch %d", ErrUnsupportedVersion, offset, kind, epoch)
		}
		sequence := binary.BigEndian.Uint64(header[8:16])
		if sequence <= lastSequence {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: non-monotonic sequence", ErrCorrupt, offset)
		}
		payloadLength := binary.BigEndian.Uint32(header[16:20])
		if payloadLength > maxPayloadSize {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: payload too large", ErrCorrupt, offset)
		}
		// Epoch 4 carries a previous-hash and a MAC between the base header
		// and the payload. They are read unconditionally (so offsets are
		// always correct), but only checked when a key is available —
		// callers without one get the same checksum-only treatment epochs
		// 1-3 always get.
		var previousHash, frameMAC [chainMACSize]byte
		if authenticatedFrameEpoch(epoch) {
			chainTail := make([]byte, chainPreviousHashSize+chainMACSize)
			if _, err := io.ReadFull(file, chainTail); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					return Watermark{Generation: generation, Offset: offset, Sequence: lastSequence}, true, nil
				}
				return Watermark{}, false, err
			}
			copy(previousHash[:], chainTail[:chainPreviousHashSize])
			copy(frameMAC[:], chainTail[chainPreviousHashSize:])
		}
		payload := make([]byte, payloadLength)
		if _, err := io.ReadFull(file, payload); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return Watermark{Generation: generation, Offset: offset, Sequence: lastSequence}, true, nil
			}
			return Watermark{}, false, err
		}
		checksum := crc32.NewIEEE()
		checksum.Write(header[4:20])
		checksum.Write(payload)
		if checksum.Sum32() != binary.BigEndian.Uint32(header[20:24]) {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: checksum mismatch", ErrCorrupt, offset)
		}
		if authenticatedFrameEpoch(epoch) && verifier.verify() {
			if previousHash != verifier.hash {
				return Watermark{}, false, fmt.Errorf("%w at offset %d: chain link does not match the running hash", ErrTampered, offset)
			}
			mac := hmac.New(sha256.New, verifier.key)
			mac.Write(header)
			mac.Write(previousHash[:])
			mac.Write(payload)
			expected := mac.Sum(nil)
			if !hmac.Equal(expected, frameMAC[:]) {
				return Watermark{}, false, fmt.Errorf("%w at offset %d: MAC does not authenticate", ErrTampered, offset)
			}
			verifier.hash = sha256.Sum256(expected)
			verifier.sequence = sequence
			verifier.sawFrames = true
		}
		var event Event
		if err := json.Unmarshal(payload, &event); err != nil {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: invalid event: %v", ErrCorrupt, offset, err)
		}
		if event.Kind != kind {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: event kind mismatch", ErrCorrupt, offset)
		}
		// Each epoch asserts only what its own writer promised. A v2 frame
		// promised a lease mode on accounting events; v3 and v4 promise the
		// period's identity, and may carry a reservation written through the
		// older path that never had a lease mode to record.
		if epoch == frameVersionCurrent {
			if kind == EventReservationCreated && event.LeaseMode == "" || kind == EventAttemptSettled && event.LeaseMode == "" {
				return Watermark{}, false, fmt.Errorf("%w at offset %d: v2 accounting event is missing its payload epoch fields", ErrCorrupt, offset)
			}
		}
		if (epoch == frameVersionPeriod || authenticatedFrameEpoch(epoch)) && event.PeriodTimezone == "" {
			return Watermark{}, false, fmt.Errorf("%w at offset %d: v%d event is missing its period identity", ErrCorrupt, offset, epoch)
		}
		nextOffset := offset + int64(headerSizeForEpoch(epoch)) + int64(payloadLength)
		if authenticatedFrameEpoch(epoch) && verifier.verify() {
			verifier.offset = nextOffset
		}
		if visit != nil {
			var recordHash [32]byte
			if authenticatedFrameEpoch(epoch) {
				recordHash = sha256.Sum256(frameMAC[:])
			}
			if err := visit(Record{Generation: generation, Sequence: sequence, Offset: nextOffset, Epoch: epoch, Event: event, PreviousHash: previousHash, Hash: recordHash}); err != nil {
				return Watermark{}, false, visitError{err}
			}
		}
		offset = nextOffset
		lastSequence = sequence
	}
}

func headerSizeForEpoch(epoch byte) int {
	if authenticatedFrameEpoch(epoch) {
		return chainHeaderSize
	}
	return frameHeaderSize
}

func writeFull(writer io.Writer, value []byte) error {
	for len(value) > 0 {
		written, err := writer.Write(value)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		value = value[written:]
	}
	return nil
}
