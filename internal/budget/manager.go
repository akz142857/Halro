package budget

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/id"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/provider"
)

var (
	ErrExceeded            = errors.New("daily budget exceeded")
	ErrRunExceeded         = errors.New("run budget exceeded")
	ErrRunPriceUnavailable = errors.New("run budget requires a known price")
	ErrInvalidAmount       = errors.New("invalid accounting amount")
	ErrRunNotFound         = errors.New("run was not found")
	ErrRunNotActive        = errors.New("run is not active")
	ErrWorkUnitClosed      = errors.New("work unit is closed")
	ErrWorkUnitNotFound    = errors.New("work unit was not found")
	ErrResourceLimit       = errors.New("run governance resource limit exceeded")
	ErrIdempotencyConflict = errors.New("idempotency key conflicts with another request")
)

type Attempt struct {
	domain.CacheWriteRateEvidence
	ProviderResourceID          string
	FixedFeeExempt              bool
	RequestID                   string
	AttemptID                   string
	ProjectID                   string
	WorkUnitID                  string
	RunID                       string
	Period                      Period
	ReservationMicrosUSD        int64
	KeyID                       string
	RouteID                     string
	DeploymentID                string
	ProviderID                  string
	OfferingID                  domain.ProviderOfferingID
	ProfileID                   domain.ProviderProfileID
	AccountRegionID             domain.ProviderRegionID
	RequestedModel              string
	ProviderModel               string
	ProviderPrimitive           provider.Primitive
	AttemptNumber               int
	RetryCount                  int
	FallbackCount               int
	LeaseMode                   ledger.LeaseMode
	PriceSnapshot               *domain.PriceSnapshot
	PreparedInputTokens         int64
	PreparedOutputTokens        int64
	RecoveryKey                 string
	ReservationSequence         uint64
	UnknownPolicyEvidence       *domain.UnknownPricePolicyEvidence
	TokenGuardPricingViewDigest string
}

type Request struct {
	RequestID  string
	ProjectID  string
	WorkUnitID string
	RunID      string
	// Period is fixed when the request is accepted and inherited by every
	// event that follows it. A request that outlives a period boundary settles
	// in the period it began in, matching how its price snapshot is pinned.
	Period         Period
	KeyID          string
	RequestedModel string
}

type AttemptMetadata struct {
	// Legacy reservations have no price snapshot but still know the prepared bounds.
	PreparedInputTokens, PreparedOutputTokens int64
	domain.CacheWriteRateEvidence
	ProviderResourceID string
	FixedFeeExempt     bool
	RouteID            string
	DeploymentID       string
	ProviderID         string
	OfferingID         domain.ProviderOfferingID
	ProfileID          domain.ProviderProfileID
	AccountRegionID    domain.ProviderRegionID
	ProviderModel      string
	ProviderPrimitive  provider.Primitive
	AttemptNumber      int
	RetryCount         int
	FallbackCount      int
}

type LeaseSpec struct {
	AttemptID                   string
	Mode                        ledger.LeaseMode
	ReservationMicrosUSD        int64
	PriceSnapshot               *domain.PriceSnapshot
	PreparedInputTokens         int64
	PreparedOutputTokens        int64
	RecoveryKey                 string
	UnknownPolicyEvidence       *domain.UnknownPricePolicyEvidence
	TokenGuardPricingViewDigest string
}

type Settlement struct {
	CompleteResourceRequest bool
	VideoSeconds            int64
	EstimatedInputTokens    int64
	EstimatedOutputTokens   int64
	CommittedMicrosUSD      int64
	ProviderInputTokens     int64
	ProviderOutputTokens    int64
	// The cache tiers are breakdown subsets of ProviderInputTokens, recorded so
	// the ledger can show why a request cost what it did and so a later pricing
	// version can re-rate the span without replaying provider traffic.
	ProviderCachedInputTokens     int64
	ProviderCacheWriteInputTokens int64
	// ProviderCacheWriteLongInputTokens is the subset of the write tier written
	// with the provider's longer cache lifetime, billed at its own rate.
	ProviderCacheWriteLongInputTokens int64
	ProviderReasoningTokens           int64
	PreparedOutputTokens              int64
	CostEstimated                     bool
	TokenEstimated                    bool
	Outcome                           string
	ErrorClass                        string
	HTTPStatus                        int
	// The upstream's own identifiers for this failure, and the phase it
	// happened in. They are carried through to the ledger so a support ticket
	// raised days later can still name the request the upstream saw; the
	// gateway narrows them before they get here.
	ProviderCode             string
	ProviderFailureReason    provider.FailureReason
	Retryable                bool
	Ambiguous                bool
	FailureSemanticsRecorded bool
	ProviderRequestID        string
	FailurePhase             string
	LatencyMillis            int64
	// OccurredAt is reserved for deterministic recovery events. Normal
	// callers leave it zero and the manager captures its clock at commit.
	OccurredAt time.Time
}

type GovernanceIntent struct {
	Operation          string
	IdempotencyKeyHash string
	RequestFingerprint string
}

func (i GovernanceIntent) validate() error {
	if i.Operation == "" || !domain.ValidSHA256Label(i.IdempotencyKeyHash) || !domain.ValidSHA256Label(i.RequestFingerprint) {
		return errors.New("governance idempotency evidence is invalid")
	}
	return nil
}

type Manager struct {
	resourceSettlementMu sync.Mutex
	requestLocks         transitionLocks
	reservationLocks     transitionLocks
	projectLocks         sync.Map
	applyMu              sync.Mutex
	applyWaiters         map[uint64]chan struct{}
	applyErr             error
	observerMu           sync.RWMutex
	log                  *ledger.Log
	state                *ledger.State
	periods              *PeriodResolver
	now                  func() time.Time
	observers            []func(ledger.Record)
	recoveryMu           sync.RWMutex
	recovery             RecoveryStats

	lockAcquisitions atomic.Uint64
	lockWaitNanos    atomic.Int64
	lockHeldNanos    atomic.Int64

	hotStateLimit      int64
	hotStateRejections [hotStateEntries]atomic.Uint64
	openRequests       openRequests
}

type RecoveryStats struct {
	PendingObserved       uint64
	ReleasedNotStarted    uint64
	ConservativelySettled uint64
	Failures              uint64
	OldestObservedAge     time.Duration
}

func (m *Manager) RecoveryStats() RecoveryStats {
	m.recoveryMu.RLock()
	defer m.recoveryMu.RUnlock()
	return m.recovery
}

func (m *Manager) AddObserver(observer func(ledger.Record)) {
	if observer == nil {
		return
	}
	m.observerMu.Lock()
	m.observers = append(m.observers, observer)
	m.observerMu.Unlock()
}

// Options carries the dependencies a caller may substitute. Everything here has a working
// default, so New remains the normal entry point.
type Options struct {
	// Now supplies the clock that buckets a request into its accounting period. Tests that
	// assert on a specific period must set it: the manager derives PeriodID itself, so a
	// clock injected anywhere else — the gateway service, for instance — does not move the
	// bucket, and an assertion written against a fixed date silently starts failing the
	// next day.
	Now func() time.Time
	// MaxHotStateBytes is the accounting state's size beyond which new
	// requests, Work Units and Runs are refused with ErrHotStateFull. Zero
	// sets no limit.
	MaxHotStateBytes int64
}

func New(log *ledger.Log, state *ledger.State, periods *PeriodResolver) (*Manager, error) {
	return NewWithOptions(log, state, periods, Options{})
}

func NewWithOptions(
	log *ledger.Log,
	state *ledger.State,
	periods *PeriodResolver,
	options Options,
) (*Manager, error) {
	if log == nil || state == nil || periods == nil {
		return nil, errors.New("ledger log, state, and period resolver are required")
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	manager := &Manager{
		log:          log,
		state:        state,
		periods:      periods,
		now:          options.Now,
		applyWaiters: make(map[uint64]chan struct{}),

		hotStateLimit: options.MaxHotStateBytes,
	}
	return manager, nil
}

// Periods exposes the resolver so callers that must report a period — the
// Admin API, diagnostics — read the same one the ledger is written with.
func (m *Manager) Periods() *PeriodResolver { return m.periods }

// inAccountingZone renders an instant in the accounting zone. The instant is
// unchanged; only the offset a ledger event serializes with is. Falling back to
// the value as given is deliberate: a zone that cannot be loaded must not
// silently reinterpret a timestamp.
func (m *Manager) inAccountingZone(instant time.Time) time.Time {
	location, err := m.periods.LocationAt(instant)
	if err != nil {
		return instant
	}
	return instant.In(location)
}

func (m *Manager) localNow() time.Time {
	return m.inAccountingZone(m.now())
}

func (m *Manager) governanceLock(projectID string) func() {
	value, _ := m.projectLocks.LoadOrStore(projectID, newProjectAdmission())
	admission := value.(*projectAdmission)
	admission.lifecycle.Lock()
	return admission.lifecycle.Unlock
}

func (m *Manager) governanceReadLock(projectID string) func() {
	value, _ := m.projectLocks.LoadOrStore(projectID, newProjectAdmission())
	admission := value.(*projectAdmission)
	admission.lifecycle.RLock()
	return admission.lifecycle.RUnlock
}

func (m *Manager) CreateWorkUnit(ctx context.Context, projectID, keyID string, maxOpen int64, intent GovernanceIntent) (domain.WorkUnit, bool, error) {
	return m.CreateWorkUnitWithDefinitions(ctx, projectID, keyID, maxOpen, nil, intent)
}

func (m *Manager) CreateWorkUnitWithDefinitions(ctx context.Context, projectID, keyID string, maxOpen int64, definitions []domain.OutcomeDefinitionRef, intent GovernanceIntent) (domain.WorkUnit, bool, error) {
	if projectID == "" || keyID == "" || maxOpen <= 0 || maxOpen > domain.MaxOpenWorkUnits {
		return domain.WorkUnit{}, false, ErrResourceLimit
	}
	if err := intent.validate(); err != nil {
		return domain.WorkUnit{}, false, err
	}
	unlock := m.governanceLock(projectID)
	defer unlock()
	previous, replayed, err := m.state.GovernanceIdempotency(projectID, intent.Operation, intent.IdempotencyKeyHash)
	if err != nil {
		return domain.WorkUnit{}, false, err
	}
	if replayed {
		if previous.RequestFingerprint != intent.RequestFingerprint {
			return domain.WorkUnit{}, false, ErrIdempotencyConflict
		}
		workUnit, found, err := m.state.WorkUnit(previous.WorkUnitID)
		if err != nil {
			return domain.WorkUnit{}, false, err
		}
		if !found {
			return domain.WorkUnit{}, false, errors.New("idempotent work unit is absent from accounting state")
		}
		return workUnit, true, nil
	}
	if err := m.admitGrowth(hotStateWorkUnit); err != nil {
		return domain.WorkUnit{}, false, err
	}
	if int64(m.state.OpenWorkUnitCount(projectID)) >= maxOpen {
		return domain.WorkUnit{}, false, ErrResourceLimit
	}
	workUnitID, err := id.New("wku")
	if err != nil {
		return domain.WorkUnit{}, false, err
	}
	eventID, err := id.New("evt")
	if err != nil {
		return domain.WorkUnit{}, false, err
	}
	now := m.localNow()
	period, err := m.periods.PeriodAt(now)
	if err != nil {
		return domain.WorkUnit{}, false, err
	}
	event := ledger.Event{
		EventID: eventID, Kind: ledger.EventWorkUnitCreated,
		ProjectID: projectID, KeyID: keyID, WorkUnitID: workUnitID, OccurredAt: now,
		Operation: intent.Operation, IdempotencyKeyHash: intent.IdempotencyKeyHash, RequestFingerprint: intent.RequestFingerprint,
		OutcomeDefinitions: slices.Clone(definitions),
	}
	period.Stamp(&event)
	if err := m.appendApply(ctx, event); err != nil {
		return domain.WorkUnit{}, false, err
	}
	workUnit, ok, err := m.state.WorkUnit(workUnitID)
	if err != nil {
		return domain.WorkUnit{}, false, err
	}
	if !ok {
		return domain.WorkUnit{}, false, errors.New("created work unit is absent from accounting state")
	}
	return workUnit, false, nil
}

func (m *Manager) CloseWorkUnit(ctx context.Context, projectID, keyID, workUnitID string, intent GovernanceIntent) (domain.WorkUnit, bool, error) {
	if projectID == "" || keyID == "" || workUnitID == "" {
		return domain.WorkUnit{}, false, ErrWorkUnitNotFound
	}
	if err := intent.validate(); err != nil {
		return domain.WorkUnit{}, false, err
	}
	unlock := m.governanceLock(projectID)
	defer unlock()
	previous, replayed, err := m.state.GovernanceIdempotency(projectID, intent.Operation, intent.IdempotencyKeyHash)
	if err != nil {
		return domain.WorkUnit{}, false, err
	}
	if replayed {
		if previous.RequestFingerprint != intent.RequestFingerprint {
			return domain.WorkUnit{}, false, ErrIdempotencyConflict
		}
		workUnit, found, err := m.state.WorkUnit(previous.WorkUnitID)
		if err != nil {
			return domain.WorkUnit{}, false, err
		}
		if !found {
			return domain.WorkUnit{}, false, errors.New("idempotent work unit is absent from accounting state")
		}
		return workUnit, true, nil
	}
	workUnit, ok, err := m.state.WorkUnit(workUnitID)
	if err != nil {
		return domain.WorkUnit{}, false, err
	}
	if !ok || workUnit.ProjectID != projectID {
		return domain.WorkUnit{}, false, ErrWorkUnitNotFound
	}
	if workUnit.Status == domain.WorkUnitClosed {
		return workUnit, true, nil
	}
	eventID, err := id.New("evt")
	if err != nil {
		return domain.WorkUnit{}, false, err
	}
	now := m.localNow()
	period, err := m.periods.PeriodAt(now)
	if err != nil {
		return domain.WorkUnit{}, false, err
	}
	event := ledger.Event{
		EventID: eventID, Kind: ledger.EventWorkUnitClosed,
		ProjectID: projectID, KeyID: keyID, WorkUnitID: workUnitID, OccurredAt: now,
		Operation: intent.Operation, IdempotencyKeyHash: intent.IdempotencyKeyHash, RequestFingerprint: intent.RequestFingerprint,
	}
	period.Stamp(&event)
	if err := m.appendApply(ctx, event); err != nil {
		return domain.WorkUnit{}, false, err
	}
	closed, _, err := m.state.WorkUnit(workUnitID)
	return closed, false, err
}

func (m *Manager) CreateRun(
	ctx context.Context,
	projectID, keyID, workUnitID string,
	budgetMicrosUSD int64,
	ttl time.Duration,
	maxActive int64,
	intent GovernanceIntent,
) (domain.Run, bool, error) {
	if projectID == "" || keyID == "" || workUnitID == "" || budgetMicrosUSD <= 0 ||
		ttl <= 0 || ttl > time.Duration(domain.MaxRunTTLSeconds)*time.Second ||
		maxActive <= 0 || maxActive > domain.MaxActiveRuns {
		return domain.Run{}, false, ErrResourceLimit
	}
	if err := intent.validate(); err != nil {
		return domain.Run{}, false, err
	}
	unlock := m.governanceLock(projectID)
	defer unlock()
	previous, replayed, err := m.state.GovernanceIdempotency(projectID, intent.Operation, intent.IdempotencyKeyHash)
	if err != nil {
		return domain.Run{}, false, err
	}
	if replayed {
		if previous.RequestFingerprint != intent.RequestFingerprint {
			return domain.Run{}, false, ErrIdempotencyConflict
		}
		run, found, err := m.state.Run(previous.RunID)
		if err != nil {
			return domain.Run{}, false, err
		}
		if !found {
			return domain.Run{}, false, errors.New("idempotent run is absent from accounting state")
		}
		run, _, err = m.Run(projectID, run.ID)
		return run, true, err
	}
	if err := m.admitGrowth(hotStateRun); err != nil {
		return domain.Run{}, false, err
	}
	workUnit, ok, err := m.state.WorkUnit(workUnitID)
	if err != nil {
		return domain.Run{}, false, err
	}
	if !ok || workUnit.ProjectID != projectID || workUnit.Status != domain.WorkUnitOpen {
		return domain.Run{}, false, ErrWorkUnitClosed
	}
	now := m.localNow()
	active := int64(0)
	for _, run := range m.state.LiveRuns(projectID) {
		if now.Before(run.ExpiresAt) {
			active++
		}
	}
	if active >= maxActive || m.state.WorkUnitRunCount(workUnitID) >= domain.MaxRunsPerWorkUnit {
		return domain.Run{}, false, ErrResourceLimit
	}
	runID, err := id.New("run")
	if err != nil {
		return domain.Run{}, false, err
	}
	eventID, err := id.New("evt")
	if err != nil {
		return domain.Run{}, false, err
	}
	period, err := m.periods.PeriodAt(now)
	if err != nil {
		return domain.Run{}, false, err
	}
	event := ledger.Event{
		EventID: eventID, Kind: ledger.EventRunCreated,
		ProjectID: projectID, KeyID: keyID, WorkUnitID: workUnitID, RunID: runID,
		RunBudgetMicrosUSD: budgetMicrosUSD, RunExpiresAt: now.Add(ttl), OccurredAt: now,
		Operation: intent.Operation, IdempotencyKeyHash: intent.IdempotencyKeyHash, RequestFingerprint: intent.RequestFingerprint,
	}
	period.Stamp(&event)
	if err := m.appendApply(ctx, event); err != nil {
		return domain.Run{}, false, err
	}
	run, ok, err := m.state.Run(runID)
	if err != nil {
		return domain.Run{}, false, err
	}
	if !ok {
		return domain.Run{}, false, errors.New("created run is absent from accounting state")
	}
	run, _, err = m.Run(projectID, run.ID)
	return run, false, err
}

func (m *Manager) CloseRun(ctx context.Context, projectID, keyID, workUnitID, runID, reason string, intent GovernanceIntent) (domain.Run, bool, error) {
	if projectID == "" || keyID == "" || workUnitID == "" || runID == "" || len(reason) == 0 || len(reason) > 64 {
		return domain.Run{}, false, ErrRunNotFound
	}
	if err := intent.validate(); err != nil {
		return domain.Run{}, false, err
	}
	unlock := m.governanceLock(projectID)
	defer unlock()
	previous, replayed, err := m.state.GovernanceIdempotency(projectID, intent.Operation, intent.IdempotencyKeyHash)
	if err != nil {
		return domain.Run{}, false, err
	}
	if replayed {
		if previous.RequestFingerprint != intent.RequestFingerprint {
			return domain.Run{}, false, ErrIdempotencyConflict
		}
		run, found, err := m.state.Run(previous.RunID)
		if err != nil {
			return domain.Run{}, false, err
		}
		if !found {
			return domain.Run{}, false, errors.New("idempotent run is absent from accounting state")
		}
		run, _, err = m.Run(projectID, run.ID)
		return run, true, err
	}
	run, ok, err := m.state.Run(runID)
	if err != nil {
		return domain.Run{}, false, err
	}
	if !ok || run.ProjectID != projectID || run.WorkUnitID != workUnitID {
		return domain.Run{}, false, ErrRunNotFound
	}
	// An archived Run is finished: closed, or expired with its Work Unit
	// closed and nothing in flight. Nothing can be appended for it any more,
	// so a close is answered with the Run as it was archived.
	if run.Status == domain.RunClosed || !m.state.HoldsRun(runID) {
		run, _, err = m.Run(projectID, run.ID)
		return run, true, err
	}
	// Establish the close/admission order before appending. An admission that
	// already won is allowed to make its reservation durable; once closing is
	// visible here, later admissions fail without writing or reaching Provider.
	finishClose := m.beginRunClose(projectID, runID)
	defer finishClose()
	eventID, err := id.New("evt")
	if err != nil {
		return domain.Run{}, false, err
	}
	now := m.localNow()
	period, err := m.periods.PeriodAt(now)
	if err != nil {
		return domain.Run{}, false, err
	}
	event := ledger.Event{
		EventID: eventID, Kind: ledger.EventRunClosed,
		ProjectID: projectID, KeyID: keyID, WorkUnitID: workUnitID, RunID: runID,
		CloseReason: reason, OccurredAt: now,
		Operation: intent.Operation, IdempotencyKeyHash: intent.IdempotencyKeyHash, RequestFingerprint: intent.RequestFingerprint,
	}
	period.Stamp(&event)
	if err := m.appendApply(ctx, event); err != nil {
		return domain.Run{}, false, err
	}
	closed, _, err := m.Run(projectID, runID)
	return closed, false, err
}

func (m *Manager) WorkUnit(projectID, workUnitID string) (domain.WorkUnit, bool, error) {
	workUnit, ok, err := m.state.WorkUnit(workUnitID)
	return workUnit, ok && (projectID == "" || workUnit.ProjectID == projectID), err
}

func (m *Manager) Run(projectID, runID string) (domain.Run, bool, error) {
	run, ok, err := m.state.Run(runID)
	if err != nil || !ok || (projectID != "" && run.ProjectID != projectID) {
		return domain.Run{}, false, err
	}
	return m.WithBudgetState(run), true, nil
}

// WithBudgetState adds the in-memory admissions not yet durable to a Run's
// budget figures. A Run that has left the state has none.
func (m *Manager) WithBudgetState(run domain.Run) domain.Run {
	admission, unlock := m.lockProject(run.ProjectID)
	defer unlock()
	if held, ok, err := m.state.Run(run.ID); err == nil && ok {
		run = held
	}
	return domain.WithRunBudgetState(run, admission.runPending[run.ID])
}

func (m *Manager) ActiveRun(projectID, runID string) (domain.Run, error) {
	unlock := m.governanceLock(projectID)
	defer unlock()
	run, ok, err := m.state.Run(runID)
	if err != nil {
		return domain.Run{}, err
	}
	if !ok || run.ProjectID != projectID {
		return domain.Run{}, ErrRunNotFound
	}
	if run.Status != domain.RunActive || !m.localNow().Before(run.ExpiresAt) {
		return domain.Run{}, ErrRunNotActive
	}
	return run, nil
}

// lockProject serializes one project's admission decisions — reading its balance
// and deciding whether one more reservation fits — and nothing else.
//
// It is never held across a Ledger append. That is a protocol rule, not an
// accident of the current code: holding it across the append made a project's
// request rate a function of fsync latency, since its events could then never
// share a WAL batch (ADR 0018). A durable step added inside this lock would grow
// the ceiling straight back.
//
// The events that carry no decision — request accepted, attempt started,
// settled, finalized — take no lock at all. Ordering does not come from here:
// ledger.State applies records in WAL sequence order globally, and per-attempt
// causality comes from callers awaiting each step before the next, which
// Service.startAttempt does. A caller that fired an attempt's events
// concurrently would break that, and no lock in this package would save it.
//
// Wait and hold times are accumulated because the remaining contention is
// otherwise invisible in production: an operator sees latency rise with nothing
// to attribute it to. Deliberately aggregate, with no project label, since
// project count is unbounded and high-cardinality labels are not allowed.
// projectAdmission is one project's admission state. The pending amounts live
// here rather than in a map shared by every project, because the lock guarding
// them is per-project: a shared map would be written under different locks by
// different projects, which is a data race and not a subtle one — the
// multi-project benchmark hit it on the first run.
type projectAdmission struct {
	mu sync.Mutex
	// lifecycle orders Work Unit/Run create/close against attached request
	// acceptance. Requests share the read side so their durable acceptance can
	// batch; control-plane mutations take the write side and wait until every
	// acceptance that won the order is visible in the Ledger.
	lifecycle sync.RWMutex
	// pending is spend admitted but not yet visible in the Ledger's own balance,
	// keyed by period so a request near midnight counts against its own day.
	pending map[ledger.BalanceKey]int64
	// Settlement arithmetic is independent of reservation admission.
	settlementMu sync.Mutex
	settling     map[ledger.BalanceKey]ledger.Balance
	runSettling  map[string]int64
	// runPending is the lifetime Run counterpart to pending. runAdmissions
	// keeps a close operation behind reservations that won the decision first;
	// closingRuns makes a close that won first reject later reservations while
	// its event is appended outside this lock.
	runPending    map[string]int64
	runAdmissions map[string]int
	closingRuns   map[string]bool
	changed       *sync.Cond
}

func newProjectAdmission() *projectAdmission {
	admission := &projectAdmission{}
	admission.changed = sync.NewCond(&admission.mu)
	return admission
}

func (m *Manager) beginRunClose(projectID, runID string) func() {
	admission, unlock := m.lockProject(projectID)
	if admission.closingRuns == nil {
		admission.closingRuns = make(map[string]bool)
	}
	admission.closingRuns[runID] = true
	for admission.runAdmissions[runID] > 0 {
		admission.changed.Wait()
	}
	unlock()
	return func() {
		admission, unlock := m.lockProject(projectID)
		delete(admission.closingRuns, runID)
		admission.changed.Broadcast()
		unlock()
	}
}

func (m *Manager) projectAdmission(projectID string) *projectAdmission {
	value, loaded := m.projectLocks.Load(projectID)
	if !loaded {
		value, _ = m.projectLocks.LoadOrStore(projectID, newProjectAdmission())
	}
	return value.(*projectAdmission)
}

func (m *Manager) lockProject(projectID string) (*projectAdmission, func()) {
	admission := m.projectAdmission(projectID)
	waitStarted := time.Now()
	admission.mu.Lock()
	held := time.Now()
	m.lockWaitNanos.Add(int64(held.Sub(waitStarted)))
	m.lockAcquisitions.Add(1)
	return admission, func() {
		m.lockHeldNanos.Add(int64(time.Since(held)))
		admission.mu.Unlock()
	}
}

// ProjectLockStats reports contention on the per-project accounting lock.
// Acquisitions is the denominator for both durations.
type ProjectLockStats struct {
	Acquisitions uint64
	WaitDuration time.Duration
	HeldDuration time.Duration
}

func (m *Manager) ProjectLockStats() ProjectLockStats {
	return ProjectLockStats{
		Acquisitions: m.lockAcquisitions.Load(),
		WaitDuration: time.Duration(m.lockWaitNanos.Load()),
		HeldDuration: time.Duration(m.lockHeldNanos.Load()),
	}
}

// admit decides whether one more reservation fits the project's daily budget,
// and records it as spent until the Ledger says so itself.
//
// The count has to include reservations that were admitted but whose events are
// still in flight, or two concurrent requests would both read the same balance,
// both pass the same check, and both be let through. pendingAdmitted holds them
// for exactly that window: an amount is added here, under the lock, and removed
// only after Apply has made it visible in state.Balance. So it is counted in one
// of the two places at every instant and in neither at none, which is the only
// interval that could admit the same headroom twice.
//
// The reverse overlap does exist — between Apply and the release it is counted
// in both — and that direction is safe: it can only refuse at the very edge of
// a budget, never overspend it.
func (m *Manager) admit(key ledger.BalanceKey, dailyBudgetMicrosUSD, reservationMicrosUSD int64, counted bool) error {
	return m.admitForRun(key, dailyBudgetMicrosUSD, reservationMicrosUSD, counted, "", "", time.Time{})
}

func (m *Manager) admitForRun(key ledger.BalanceKey, dailyBudgetMicrosUSD, reservationMicrosUSD int64, counted bool, workUnitID, runID string, now time.Time) error {
	admission, unlock := m.lockProject(key.ProjectID)
	defer unlock()
	balance := m.state.Balance(key.ProjectID, key.PeriodID, key.TimezoneVersion)
	total, err := checkedAdd(balance.CommittedMicrosUSD, balance.ReservedMicrosUSD)
	if err != nil {
		return err
	}
	if total, err = checkedAdd(total, admission.pending[key]); err != nil {
		return err
	}
	if counted {
		if total, err = checkedAdd(total, reservationMicrosUSD); err != nil {
			return err
		}
	}
	if dailyBudgetMicrosUSD > 0 && total > dailyBudgetMicrosUSD {
		return ErrExceeded
	}
	if runID != "" {
		run, ok, err := m.state.Run(runID)
		if err != nil {
			return err
		}
		if !ok || run.ProjectID != key.ProjectID || run.WorkUnitID != workUnitID {
			return ErrRunNotFound
		}
		if admission.closingRuns[runID] || run.Status != domain.RunActive || !now.Before(run.ExpiresAt) {
			return ErrRunNotActive
		}
		runTotal, err := checkedAdd(run.CommittedMicrosUSD, run.ReservedMicrosUSD)
		if err != nil {
			return err
		}
		if runTotal, err = checkedAdd(runTotal, admission.runPending[runID]); err != nil {
			return err
		}
		if counted {
			if runTotal, err = checkedAdd(runTotal, reservationMicrosUSD); err != nil {
				return err
			}
		}
		if runTotal > run.BudgetMicrosUSD {
			return ErrRunExceeded
		}
	}
	if counted {
		if admission.pending == nil {
			admission.pending = make(map[ledger.BalanceKey]int64)
		}
		admission.pending[key] += reservationMicrosUSD
		if runID != "" {
			if admission.runPending == nil {
				admission.runPending = make(map[string]int64)
			}
			admission.runPending[runID] += reservationMicrosUSD
		}
	}
	if runID != "" {
		if admission.runAdmissions == nil {
			admission.runAdmissions = make(map[string]int)
		}
		admission.runAdmissions[runID]++
	}
	return nil
}

// admittedForTest reports spend admitted but not yet handed to the Ledger. Tests
// assert it drains to zero: an amount left here would hold budget headroom for
// the rest of the period with nothing to release it.
func (m *Manager) admittedForTest(key ledger.BalanceKey) int64 {
	admission, unlock := m.lockProject(key.ProjectID)
	defer unlock()
	return admission.pending[key]
}

// releaseAdmitted hands the amount over to the Ledger's own accounting. It runs
// after the append has either applied or failed, on the same goroutine that
// admitted it, so nothing has to record whose amount to remove.
func (m *Manager) releaseAdmitted(key ledger.BalanceKey, reservationMicrosUSD int64) {
	m.releaseAdmittedForRun(key, reservationMicrosUSD, "")
}

func (m *Manager) releaseAdmittedForRun(key ledger.BalanceKey, reservationMicrosUSD int64, runID string) {
	admission, unlock := m.lockProject(key.ProjectID)
	defer unlock()
	if remaining := admission.pending[key] - reservationMicrosUSD; remaining > 0 {
		admission.pending[key] = remaining
	} else {
		// Keyed by period, so entries would otherwise accumulate one per day.
		delete(admission.pending, key)
	}
	if runID != "" {
		if remaining := admission.runPending[runID] - reservationMicrosUSD; remaining > 0 {
			admission.runPending[runID] = remaining
		} else {
			delete(admission.runPending, runID)
		}
		if remaining := admission.runAdmissions[runID] - 1; remaining > 0 {
			admission.runAdmissions[runID] = remaining
		} else {
			delete(admission.runAdmissions, runID)
		}
		admission.changed.Broadcast()
	}
}

// BeginAttempt checks the project budget and durably reserves spend before an
// upstream provider can receive the request. A zero budget means unlimited.
func (m *Manager) BeginAttempt(
	ctx context.Context,
	projectID string,
	dailyBudgetMicrosUSD int64,
	requestID string,
	reservationMicrosUSD int64,
) (Attempt, error) {
	if projectID == "" || requestID == "" {
		return Attempt{}, errors.New("project and request IDs are required")
	}
	request, err := m.BeginRequest(ctx, projectID, requestID)
	if err != nil {
		return Attempt{}, err
	}
	return m.ReserveAttempt(ctx, request, dailyBudgetMicrosUSD, reservationMicrosUSD)
}

func (m *Manager) BeginRequest(ctx context.Context, projectID, requestID string) (Request, error) {
	return m.BeginRequestDetailed(ctx, projectID, "", requestID, "")
}

func (m *Manager) BeginRequestDetailed(
	ctx context.Context,
	projectID, keyID, requestID, requestedModel string,
) (Request, error) {
	return m.BeginRequestAttributed(ctx, projectID, keyID, requestID, requestedModel, "", "")
}

func (m *Manager) BeginRequestAttributed(
	ctx context.Context,
	projectID, keyID, requestID, requestedModel, workUnitID, runID string,
) (Request, error) {
	if projectID == "" || requestID == "" {
		return Request{}, errors.New("project and request IDs are required")
	}
	eventID, err := id.New("evt")
	if err != nil {
		return Request{}, err
	}
	now := m.localNow()
	period, err := m.periods.PeriodAt(now)
	if err != nil {
		return Request{}, err
	}
	request := Request{
		RequestID: requestID, ProjectID: projectID, Period: period,
		KeyID: keyID, RequestedModel: requestedModel, WorkUnitID: workUnitID, RunID: runID,
	}
	var unlockLifecycle func()
	if runID != "" || workUnitID != "" {
		if runID == "" || workUnitID == "" {
			return Request{}, ErrRunNotFound
		}
		unlockLifecycle = m.governanceReadLock(projectID)
		defer unlockLifecycle()
		run, ok, err := m.state.Run(runID)
		if err != nil {
			return Request{}, err
		}
		if !ok || run.ProjectID != projectID || run.WorkUnitID != workUnitID {
			return Request{}, ErrRunNotFound
		}
		if run.Status != domain.RunActive || !now.Before(run.ExpiresAt) {
			return Request{}, ErrRunNotActive
		}
	}
	if err := m.admitRequest(request.RequestID); err != nil {
		return Request{}, err
	}
	event := ledger.Event{
		EventID: eventID, Kind: ledger.EventRequestAccepted,
		RequestID: request.RequestID, ProjectID: request.ProjectID,
		KeyID: request.KeyID, RequestedModel: request.RequestedModel,
		WorkUnitID: request.WorkUnitID, RunID: request.RunID,
		OccurredAt: now,
	}
	period.Stamp(&event)
	if err := m.appendApply(ctx, event); err != nil {
		m.openRequests.release(request.RequestID)
		return Request{}, err
	}
	return request, nil
}

func (m *Manager) ReserveAttempt(
	ctx context.Context,
	request Request,
	dailyBudgetMicrosUSD int64,
	reservationMicrosUSD int64,
) (Attempt, error) {
	return m.ReserveAttemptDetailed(ctx, request, dailyBudgetMicrosUSD, reservationMicrosUSD, AttemptMetadata{})
}

func (m *Manager) ReserveAttemptDetailed(
	ctx context.Context,
	request Request,
	dailyBudgetMicrosUSD int64,
	reservationMicrosUSD int64,
	metadata AttemptMetadata,
) (Attempt, error) {
	return m.reserveAttemptDetailed(ctx, request, dailyBudgetMicrosUSD, LeaseSpec{ReservationMicrosUSD: reservationMicrosUSD, PreparedInputTokens: metadata.PreparedInputTokens, PreparedOutputTokens: metadata.PreparedOutputTokens}, metadata)
}

func (m *Manager) ReserveLeaseDetailed(ctx context.Context, request Request, dailyBudgetMicrosUSD int64, spec LeaseSpec, metadata AttemptMetadata) (Attempt, error) {
	if spec.Mode == "" || spec.PriceSnapshot == nil || spec.PreparedInputTokens < 0 || spec.PreparedOutputTokens < 0 {
		return Attempt{}, ErrInvalidAmount
	}
	if !domain.ValidSHA256Label(spec.TokenGuardPricingViewDigest) {
		return Attempt{}, errors.New("token guard pricing view digest is required for a tagged lease")
	}
	if err := spec.PriceSnapshot.Validate(); err != nil {
		return Attempt{}, err
	}
	if spec.Mode == ledger.LeaseModeUnknownAllowed {
		if request.RunID != "" {
			return Attempt{}, ErrRunPriceUnavailable
		}
		if dailyBudgetMicrosUSD != 0 || spec.UnknownPolicyEvidence == nil || spec.UnknownPolicyEvidence.ProjectID != request.ProjectID {
			return Attempt{}, ErrInvalidAmount
		}
		if err := spec.UnknownPolicyEvidence.Validate(); err != nil {
			return Attempt{}, err
		}
	}
	return m.reserveAttemptDetailed(ctx, request, dailyBudgetMicrosUSD, spec, metadata)
}

func (m *Manager) reserveAttemptDetailed(
	ctx context.Context,
	request Request,
	dailyBudgetMicrosUSD int64,
	spec LeaseSpec,
	metadata AttemptMetadata,
) (Attempt, error) {
	if request.RequestID == "" || request.ProjectID == "" || request.Period.ID == "" {
		return Attempt{}, errors.New("request lease is invalid")
	}
	if dailyBudgetMicrosUSD < 0 || spec.ReservationMicrosUSD < 0 || (spec.Mode == "" && spec.ReservationMicrosUSD <= 0) {
		return Attempt{}, ErrInvalidAmount
	}
	attemptID := spec.AttemptID
	if attemptID == "" {
		var err error
		attemptID, err = id.New("att")
		if err != nil {
			return Attempt{}, err
		}
	}
	eventID, err := id.New("evt")
	if err != nil {
		return Attempt{}, err
	}
	attempt := Attempt{
		FixedFeeExempt:         metadata.FixedFeeExempt,
		ProviderResourceID:     metadata.ProviderResourceID,
		CacheWriteRateEvidence: metadata.CacheWriteRateEvidence,
		RequestID:              request.RequestID, AttemptID: attemptID, ProjectID: request.ProjectID,
		Period: request.Period, ReservationMicrosUSD: spec.ReservationMicrosUSD,
		KeyID: request.KeyID, RequestedModel: request.RequestedModel,
		WorkUnitID: request.WorkUnitID, RunID: request.RunID,
		RouteID: metadata.RouteID, DeploymentID: metadata.DeploymentID,
		ProviderID: metadata.ProviderID, ProviderModel: metadata.ProviderModel,
		ProviderPrimitive: metadata.ProviderPrimitive,
		OfferingID:        metadata.OfferingID, ProfileID: metadata.ProfileID,
		AccountRegionID: metadata.AccountRegionID,
		AttemptNumber:   metadata.AttemptNumber, RetryCount: metadata.RetryCount,
		FallbackCount:       metadata.FallbackCount,
		LeaseMode:           spec.Mode,
		PreparedInputTokens: spec.PreparedInputTokens, PreparedOutputTokens: spec.PreparedOutputTokens,
		RecoveryKey:                 spec.RecoveryKey,
		UnknownPolicyEvidence:       spec.UnknownPolicyEvidence,
		TokenGuardPricingViewDigest: spec.TokenGuardPricingViewDigest,
	}
	if spec.PriceSnapshot != nil {
		snapshot := spec.PriceSnapshot.Clone()
		attempt.PriceSnapshot = &snapshot
	}
	// Admission is a decision about money and has to be atomic against other
	// requests in the same project; the durable write does not. Holding the lock
	// across the append is what made a project's request rate a function of fsync
	// latency (ADR 0018), so the lock ends here and the append happens without
	// it.
	key := ledger.BalanceKey{ProjectID: request.ProjectID, PeriodID: request.Period.ID, TimezoneVersion: request.Period.TimezoneVersion}
	counted := spec.Mode != ledger.LeaseModeUnknownAllowed
	if err := m.admitForRun(key, dailyBudgetMicrosUSD, spec.ReservationMicrosUSD, counted, request.WorkUnitID, request.RunID, m.localNow()); err != nil {
		return Attempt{}, err
	}
	admittedHeld := false
	if counted || request.RunID != "" {
		admittedHeld = true
		// Released as soon as the reservation is applied locally (or on any
		// failure before that), so neither a failed write nor HA confirmation
		// latency holds transient admission headroom or blocks CloseRun.
		defer func() {
			if admittedHeld {
				m.releaseAdmittedForRun(key, spec.ReservationMicrosUSD, request.RunID)
			}
		}()
	}
	var reservationValue *int64
	if spec.Mode != ledger.LeaseModeUnknownAllowed {
		value := spec.ReservationMicrosUSD
		reservationValue = &value
	}
	var eventPriceSnapshot *domain.PriceSnapshot
	if attempt.PriceSnapshot != nil {
		snapshot := attempt.PriceSnapshot.Clone()
		eventPriceSnapshot = &snapshot
	}
	reserved := ledger.Event{
		FixedFeeExempt:         attempt.FixedFeeExempt,
		ProviderResourceID:     attempt.ProviderResourceID,
		CacheWriteRateEvidence: attempt.CacheWriteRateEvidence,
		EventID:                eventID,
		Kind:                   ledger.EventReservationCreated,
		RequestID:              request.RequestID,
		AttemptID:              attemptID,
		ProjectID:              request.ProjectID,
		WorkUnitID:             request.WorkUnitID,
		RunID:                  request.RunID,
		KeyID:                  request.KeyID,
		RouteID:                metadata.RouteID,
		DeploymentID:           metadata.DeploymentID,
		ProviderID:             metadata.ProviderID,
		OfferingID:             metadata.OfferingID,
		ProfileID:              metadata.ProfileID,
		AccountRegionID:        metadata.AccountRegionID,
		RequestedModel:         request.RequestedModel,
		ProviderModel:          metadata.ProviderModel,
		ProviderPrimitive:      metadata.ProviderPrimitive,
		AttemptNumber:          metadata.AttemptNumber,
		RetryCount:             metadata.RetryCount,
		FallbackCount:          metadata.FallbackCount,
		OccurredAt:             m.localNow(),
		ReservationMicrosUSD:   reservationValue,
		LeaseMode:              spec.Mode, PriceSnapshot: eventPriceSnapshot,
		PreparedInputTokens: spec.PreparedInputTokens, PreparedOutputTokens: spec.PreparedOutputTokens,
		RecoveryKey: spec.RecoveryKey, UnknownPolicyEvidence: spec.UnknownPolicyEvidence,
		TokenGuardPricingViewDigest: spec.TokenGuardPricingViewDigest,
	}
	request.Period.Stamp(&reserved)
	record, receipt, err := m.appendApplyLocal(ctx, reserved)
	if err != nil {
		return Attempt{}, err
	}
	if admittedHeld {
		m.releaseAdmittedForRun(key, spec.ReservationMicrosUSD, request.RunID)
		admittedHeld = false
	}
	attempt.ReservationSequence = record.Sequence
	if err := m.log.WaitConfirmed(ctx, receipt); err != nil {
		// The reservation is already durable and applied locally, while no
		// Provider I/O has started. Settle it locally with zero cost so the
		// project/run balance and pending lease are not leaked until restart.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		settleErr := m.Settle(cleanupCtx, attempt, Settlement{
			Outcome:      "reservation_unconfirmed",
			FailurePhase: "accounting",
		})
		cancel()
		return Attempt{}, errors.Join(err, settleErr)
	}
	return attempt, nil
}

func (a Attempt) Request() Request {
	return Request{
		RequestID: a.RequestID, ProjectID: a.ProjectID, Period: a.Period,
		KeyID: a.KeyID, RequestedModel: a.RequestedModel, WorkUnitID: a.WorkUnitID, RunID: a.RunID,
	}
}

func (m *Manager) MarkStarted(ctx context.Context, attempt Attempt) error {
	eventID, err := id.New("evt")
	if err != nil {
		return err
	}
	started := ledger.Event{
		EventID:    eventID,
		Kind:       ledger.EventAttemptStarted,
		RequestID:  attempt.RequestID,
		AttemptID:  attempt.AttemptID,
		ProjectID:  attempt.ProjectID,
		WorkUnitID: attempt.WorkUnitID, RunID: attempt.RunID,
		KeyID: attempt.KeyID, RouteID: attempt.RouteID, DeploymentID: attempt.DeploymentID, ProviderID: attempt.ProviderID,
		OfferingID: attempt.OfferingID, ProfileID: attempt.ProfileID,
		AccountRegionID: attempt.AccountRegionID,
		RequestedModel:  attempt.RequestedModel, ProviderModel: attempt.ProviderModel,
		ProviderPrimitive: attempt.ProviderPrimitive,
		AttemptNumber:     attempt.AttemptNumber, RetryCount: attempt.RetryCount,
		FallbackCount: attempt.FallbackCount,
		OccurredAt:    m.localNow(),
	}
	attempt.Period.Stamp(&started)
	return m.appendApply(ctx, started)
}

// Settle releases the reservation and commits usage and cost in one durable
// event. Callers should use a cleanup context that is independent of the client.
func (m *Manager) Settle(ctx context.Context, attempt Attempt, settlement Settlement) error {
	eventID, err := id.New("evt")
	if err != nil {
		return err
	}
	return m.settle(ctx, eventID, attempt, settlement)
}

// unservedSettlement reports an attempt that produced nothing: no tokens, no
// cost, and an outcome that is not a success. Such an attempt owes nothing, and
// that includes the fixed per-request fee — the fee pays for a request an
// upstream actually received.
//
// The price-snapshot check below has to skip it rather than re-derive a cost.
// Re-deriving one made every deterministic failure unsettleable the moment a
// price version carried a fixed fee: the reservation stayed pending for the
// life of the process, the caller was told accounting was unavailable instead of
// what the provider said, and restart recovery then charged the whole prepared
// estimate for an attempt the gateway had already established produced nothing.
// A settlement claiming success still has to match the frozen formula, so a
// served request cannot dodge the fee by reporting no tokens.
func unservedSettlement(settlement Settlement) bool {
	return settlement.CommittedMicrosUSD == 0 &&
		settlement.ProviderInputTokens == 0 &&
		settlement.ProviderOutputTokens == 0 && settlement.VideoSeconds == 0 &&
		settlement.ProviderCachedInputTokens == 0 &&
		settlement.ProviderCacheWriteInputTokens == 0 &&
		settlement.ProviderCacheWriteLongInputTokens == 0 &&
		settlement.Outcome != "success"
}

// settle deliberately does not bound CommittedMicrosUSD by the attempt's
// reservation. The reservation is an admission-time estimate; the provider
// bills for the tokens it actually served, and when it reports more billable
// output than PreparedOutputTokens estimated, the true cost is what the ledger
// must record — capping it at the reservation would silently refund real
// spend, and the price-snapshot check below would reject the capped value as
// inconsistent with the reported tokens. The settling write may therefore push
// a project past its daily ceiling; the overshoot is bounded by one attempt's
// worth of under-estimation, and admission refuses further attempts once the
// balance reflects it.
func (m *Manager) settle(ctx context.Context, eventID string, attempt Attempt, settlement Settlement) error {
	settled, err := m.settlementEvent(eventID, attempt, settlement)
	if err != nil {
		return err
	}
	return m.appendApply(ctx, settled)
}

func (m *Manager) settlementEvent(eventID string, attempt Attempt, settlement Settlement) (ledger.Event, error) {
	if settlement.CommittedMicrosUSD < 0 || settlement.VideoSeconds < 0 ||
		(settlement.VideoSeconds != 0 && (attempt.ProviderResourceID == "" || settlement.ProviderOutputTokens != 0)) ||
		settlement.ProviderInputTokens < 0 ||
		settlement.ProviderOutputTokens < 0 ||
		settlement.ProviderCachedInputTokens < 0 ||
		settlement.ProviderReasoningTokens < 0 ||
		settlement.PreparedOutputTokens < 0 || settlement.EstimatedInputTokens < 0 || settlement.EstimatedOutputTokens < 0 ||
		settlement.EstimatedInputTokens > settlement.ProviderInputTokens ||
		settlement.EstimatedOutputTokens > settlement.ProviderOutputTokens ||
		(settlement.TokenEstimated && (settlement.EstimatedInputTokens != 0 || settlement.EstimatedOutputTokens != 0)) {
		return ledger.Event{}, ErrInvalidAmount
	}
	// The tiers partition the input total. A sum that overruns it means a caller
	// added them on top instead of reporting a breakdown, which would let a
	// later re-rating charge the cached span twice.
	if settlement.billedTokens().Validate() != nil {
		return ledger.Event{}, ErrInvalidAmount
	}
	var priceSnapshot *domain.PriceSnapshot
	inputCost, outputCost, fixedCost := int64(0), int64(0), int64(0)
	if attempt.PriceSnapshot != nil {
		copy := attempt.PriceSnapshot.Clone()
		priceSnapshot = &copy
		if copy.CostValueStatus == domain.CostValueKnown && !unservedSettlement(settlement) {
			cost, costErr := copy.CalculateAttempt(settlement.billedTokens(), attempt.FixedFeeExempt)
			if costErr != nil {
				return ledger.Event{}, costErr
			}
			if cost.TotalCostMicrosUSD != settlement.CommittedMicrosUSD {
				return ledger.Event{}, fmt.Errorf("settlement cost does not match immutable price snapshot: calculated=%d committed=%d", cost.TotalCostMicrosUSD, settlement.CommittedMicrosUSD)
			}
			inputCost, outputCost, fixedCost = cost.InputCostMicrosUSD, cost.OutputCostMicrosUSD, cost.FixedCostMicrosUSD
		}
	}
	occurredAt := settlement.OccurredAt
	if occurredAt.IsZero() {
		occurredAt = m.localNow()
	} else {
		occurredAt = m.inAccountingZone(occurredAt)
	}
	var committedValue *int64
	if attempt.LeaseMode != ledger.LeaseModeUnknownAllowed {
		value := settlement.CommittedMicrosUSD
		committedValue = &value
	}
	tokenSource := ledger.TokenUsageSourceNone
	if settlement.ProviderInputTokens != 0 || settlement.ProviderOutputTokens != 0 {
		tokenSource = ledger.TokenUsageSourceProvider
		if settlement.TokenEstimated {
			tokenSource = ledger.TokenUsageSourceEstimate
		} else if settlement.EstimatedInputTokens > 0 {
			tokenSource = ledger.TokenUsageSourceMixedInput
		} else if settlement.EstimatedOutputTokens > 0 {
			tokenSource = ledger.TokenUsageSourceMixed
		}
	}
	settled := ledger.Event{
		FixedFeeExempt:          attempt.FixedFeeExempt,
		ProviderResourceID:      attempt.ProviderResourceID,
		CompleteResourceRequest: settlement.CompleteResourceRequest,
		VideoSeconds:            settlement.VideoSeconds,
		EventID:                 eventID,
		Kind:                    ledger.EventAttemptSettled,
		RequestID:               attempt.RequestID,
		AttemptID:               attempt.AttemptID,
		ProjectID:               attempt.ProjectID,
		WorkUnitID:              attempt.WorkUnitID,
		RunID:                   attempt.RunID,
		KeyID:                   attempt.KeyID,
		RouteID:                 attempt.RouteID,
		DeploymentID:            attempt.DeploymentID,
		ProviderID:              attempt.ProviderID,
		OfferingID:              attempt.OfferingID,
		ProfileID:               attempt.ProfileID,
		AccountRegionID:         attempt.AccountRegionID,
		RequestedModel:          attempt.RequestedModel,
		ProviderModel:           attempt.ProviderModel,
		ProviderPrimitive:       attempt.ProviderPrimitive,
		AttemptNumber:           attempt.AttemptNumber,
		RetryCount:              attempt.RetryCount,
		FallbackCount:           attempt.FallbackCount,
		OccurredAt:              occurredAt,
		CommittedMicrosUSD:      committedValue,
		LeaseMode:               attempt.LeaseMode, PriceSnapshot: priceSnapshot,
		InputCostMicrosUSD: inputCost, OutputCostMicrosUSD: outputCost, FixedCostMicrosUSD: fixedCost,
		ProviderInputTokens:               settlement.ProviderInputTokens,
		ProviderOutputTokens:              settlement.ProviderOutputTokens,
		EstimatedInputTokens:              settlement.EstimatedInputTokens,
		EstimatedOutputTokens:             settlement.EstimatedOutputTokens,
		ProviderCachedInputTokens:         settlement.ProviderCachedInputTokens,
		ProviderCacheWriteInputTokens:     settlement.ProviderCacheWriteInputTokens,
		ProviderCacheWriteLongInputTokens: settlement.ProviderCacheWriteLongInputTokens,
		ProviderReasoningTokens:           settlement.ProviderReasoningTokens,
		PreparedOutputTokens:              settlement.PreparedOutputTokens,
		CostEstimated:                     (settlement.CostEstimated || settlement.TokenEstimated || settlement.EstimatedInputTokens > 0 || settlement.EstimatedOutputTokens > 0) && attempt.LeaseMode != ledger.LeaseModeFree && attempt.LeaseMode != ledger.LeaseModeUnknownAllowed,
		TokenEstimated:                    settlement.TokenEstimated,
		TokenUsageSource:                  tokenSource,
		Outcome:                           settlement.Outcome,
		ErrorClass:                        settlement.ErrorClass,
		HTTPStatus:                        settlement.HTTPStatus,
		ProviderCode:                      settlement.ProviderCode,
		ProviderFailureReason:             settlement.ProviderFailureReason,
		Retryable:                         settlement.Retryable,
		Ambiguous:                         settlement.Ambiguous,
		FailureSemanticsRecorded:          settlement.FailureSemanticsRecorded,
		ProviderRequestID:                 settlement.ProviderRequestID,
		FailurePhase:                      settlement.FailurePhase,
		LatencyMillis:                     settlement.LatencyMillis,
	}
	attempt.Period.Stamp(&settled)
	return settled, nil
}

// RecoverPendingLeases resolves every durable lease before listeners become
// ready. Leases without AttemptStarted are released; started leases are
// conservatively settled from their prepared token bounds and frozen price.
func (m *Manager) RecoverPendingLeases(ctx context.Context) error {
	return m.RecoverPendingLeasesWithResources(ctx, nil)
}

type ResourceLeaseRecovery uint8

const (
	ResourceLeaseOutcomeUnknown ResourceLeaseRecovery = iota
	ResourceLeaseNotDispatched
	ResourceLeaseRetain
)

// RecoverPendingLeasesWithResources preserves started leases whose upstream
// jobs are durably named and can still be reconciled.
func (m *Manager) RecoverPendingLeasesWithResources(ctx context.Context, decisionFor func(ledger.Event) (ResourceLeaseRecovery, error)) error {
	pendingLeases := m.state.PendingLeases()
	now := m.now()
	m.recoveryMu.Lock()
	m.recovery.PendingObserved += uint64(len(pendingLeases))
	for _, pending := range pendingLeases {
		age := now.Sub(pending.Reservation.OccurredAt)
		if age > m.recovery.OldestObservedAge {
			m.recovery.OldestObservedAge = age
		}
	}
	m.recoveryMu.Unlock()
	for _, pending := range pendingLeases {
		event := pending.Reservation
		if pending.Started && event.ProviderResourceID != "" && decisionFor != nil {
			decision, err := decisionFor(event)
			if err != nil {
				return err
			}
			switch decision {
			case ResourceLeaseRetain:
				continue
			case ResourceLeaseNotDispatched:
				pending.Started = false
			}
		}
		attempt := attemptFromReservation(event)
		settlement := Settlement{Outcome: "recovered_not_started", FailurePhase: "accounting", OccurredAt: event.OccurredAt}
		if pending.Started {
			settlement = Settlement{
				ProviderInputTokens: event.PreparedInputTokens, ProviderOutputTokens: event.PreparedOutputTokens,
				PreparedOutputTokens: event.PreparedOutputTokens, TokenEstimated: true, CostEstimated: true,
				Outcome: "recovered_started_unknown_result", FailurePhase: "accounting", Ambiguous: true,
				OccurredAt: event.OccurredAt,
			}
			if event.ProviderResourceID != "" && event.ProfileID == domain.ProfileBedrockAsyncNovaReel {
				settlement.VideoSeconds, settlement.ProviderOutputTokens = event.PreparedOutputTokens, 0
				settlement.TokenEstimated = false
			}
			if event.LeaseMode == "" && event.PriceSnapshot == nil {
				// A legacy started reservation has no frozen formula. Its
				// reserved amount is the only surviving cost estimate.
				settlement.CommittedMicrosUSD = attempt.ReservationMicrosUSD
			}
			if event.PriceSnapshot != nil && event.PriceSnapshot.CostValueStatus == domain.CostValueKnown {
				// Embeddings and resource operations use ordinary input.
				// Ambiguous prompt usage uses the frozen conservative split.
				tokens := domain.BilledTokens{Input: event.PreparedInputTokens, Output: event.PreparedOutputTokens}
				if !provider.PrimitiveUsesOrdinaryInputEstimate(event.ProfileID, event.ProviderPrimitive) ||
					(event.ProviderResourceID != "" && event.ProfileID != domain.ProfileBedrockAsyncNovaReel) {
					tokens = event.PriceSnapshot.ConservativeTokens(tokens.Input, tokens.Output)
				}
				cost, err := event.PriceSnapshot.CalculateAttempt(tokens, event.FixedFeeExempt)
				if err != nil {
					return fmt.Errorf("recover attempt %q: %w", event.AttemptID, err)
				}
				settlement.ProviderCachedInputTokens = tokens.CachedInput
				settlement.ProviderCacheWriteInputTokens = tokens.CacheWrite
				settlement.ProviderCacheWriteLongInputTokens = tokens.CacheWriteLong
				settlement.CommittedMicrosUSD = cost.TotalCostMicrosUSD
			}
		}
		settlement.CompleteResourceRequest = event.ProviderResourceID != ""
		digest := sha256.Sum256([]byte("halro:accounting-recovery:v1\x00" + event.AttemptID + "\x00" + settlement.Outcome))
		eventID := "evt_recovery_" + hex.EncodeToString(digest[:12])
		if err := m.settle(ctx, eventID, attempt, settlement); err != nil {
			m.recoveryMu.Lock()
			m.recovery.Failures++
			m.recoveryMu.Unlock()
			return fmt.Errorf("recover attempt %q: %w", event.AttemptID, err)
		}
		m.recoveryMu.Lock()
		if pending.Started {
			m.recovery.ConservativelySettled++
		} else {
			m.recovery.ReleasedNotStarted++
		}
		m.recoveryMu.Unlock()
	}
	// A crash can also fall before the first reservation or between
	// settlement and finalization. Neither leaves a lease to recover.
	for _, e := range m.state.UnfinishedRequests() {
		request := Request{RequestID: e.RequestID, ProjectID: e.ProjectID, KeyID: e.KeyID, RequestedModel: e.RequestedModel, WorkUnitID: e.WorkUnitID, RunID: e.RunID, Period: PeriodFromEvent(e)}
		outcome := e.Outcome
		if outcome == "" {
			outcome = "recovered_interrupted"
		}
		if err := m.Finalize(ctx, request, outcome); err != nil {
			return fmt.Errorf("recover request %q: %w", e.RequestID, err)
		}
	}
	return nil
}

func attemptFromReservation(event ledger.Event) Attempt {
	reservation := int64(0)
	if event.ReservationMicrosUSD != nil {
		reservation = *event.ReservationMicrosUSD
	}
	return Attempt{
		FixedFeeExempt: event.FixedFeeExempt, ProviderResourceID: event.ProviderResourceID, CacheWriteRateEvidence: event.CacheWriteRateEvidence,
		RequestID: event.RequestID, AttemptID: event.AttemptID, ProjectID: event.ProjectID,
		WorkUnitID: event.WorkUnitID, RunID: event.RunID,
		Period: PeriodFromEvent(event), ReservationMicrosUSD: reservation,
		KeyID: event.KeyID, RouteID: event.RouteID, DeploymentID: event.DeploymentID,
		ProviderID: event.ProviderID, OfferingID: event.OfferingID, ProfileID: event.ProfileID,
		AccountRegionID: event.AccountRegionID,
		RequestedModel:  event.RequestedModel, ProviderModel: event.ProviderModel,
		ProviderPrimitive: event.ProviderPrimitive,
		AttemptNumber:     event.AttemptNumber, RetryCount: event.RetryCount, FallbackCount: event.FallbackCount,
		LeaseMode: event.LeaseMode, PriceSnapshot: event.PriceSnapshot,
		PreparedInputTokens: event.PreparedInputTokens, PreparedOutputTokens: event.PreparedOutputTokens,
		RecoveryKey: event.RecoveryKey, UnknownPolicyEvidence: event.UnknownPolicyEvidence,
		TokenGuardPricingViewDigest: event.TokenGuardPricingViewDigest,
	}
}

func (m *Manager) PendingResourceLeases() []ledger.Event {
	var resources []ledger.Event
	for _, pending := range m.state.PendingLeases() {
		if pending.Started && pending.Reservation.ProviderResourceID != "" {
			resources = append(resources, pending.Reservation)
		}
	}
	return resources
}

// PendingResourceAttempt reads the original price and budget reservation for a
// job. A settled job has no pending lease and needs no second settlement.
func (m *Manager) PendingResourceAttempt(resource domain.ProviderResource) (Attempt, bool) {
	if resource.AttemptID == "" {
		return Attempt{}, false
	}
	record, ok := m.state.PendingLeaseRecord(resource.AttemptID)
	if !ok || record.Event.ProjectID != resource.ProjectID || record.Event.ProviderResourceID != resource.ID {
		return Attempt{}, false
	}
	return attemptFromReservation(record.Event), true
}

func (m *Manager) SettleResource(ctx context.Context, resource domain.ProviderResource, settlement Settlement) error {
	m.resourceSettlementMu.Lock()
	defer m.resourceSettlementMu.Unlock()
	attempt, pending := m.PendingResourceAttempt(resource)
	if !pending {
		return nil
	}
	settlement.CompleteResourceRequest = true
	// Terminal job status often supplies no HTTP error. Give failed jobs
	// valid Ledger semantics without claiming details from the upstream.
	if settlement.FailurePhase == "" {
		switch settlement.Outcome {
		case "provider_error":
			settlement.FailurePhase = "provider"
			settlement.ErrorClass = string(provider.ErrorUnknown)
		case "resource_usage_unavailable":
			settlement.FailurePhase = "accounting"
		}
	}
	return m.Settle(ctx, attempt, settlement)
}

func (m *Manager) FinalizeRequest(ctx context.Context, attempt Attempt, outcome string) error {
	return m.Finalize(ctx, attempt.Request(), outcome)
}

func (m *Manager) Finalize(ctx context.Context, request Request, outcome string) error {
	finalized, err := m.finalizationEvent(request, outcome)
	if err != nil {
		return err
	}
	return m.appendApply(ctx, finalized)
}

func (m *Manager) finalizationEvent(request Request, outcome string) (ledger.Event, error) {
	eventID, err := id.New("evt")
	if err != nil {
		return ledger.Event{}, err
	}
	finalized := ledger.Event{
		EventID:    eventID,
		Kind:       ledger.EventRequestFinalized,
		RequestID:  request.RequestID,
		ProjectID:  request.ProjectID,
		WorkUnitID: request.WorkUnitID,
		RunID:      request.RunID,
		KeyID:      request.KeyID, RequestedModel: request.RequestedModel,
		OccurredAt: m.localNow(),
		Outcome:    outcome,
	}
	request.Period.Stamp(&finalized)
	return finalized, nil
}

func (m *Manager) CanGroupSettlement() bool { return m.log.CanGroupSettlement() }

// SettleAndFinalize closes a terminal unary attempt. As with Settle, an
// error leaves the caller responsible for finalizing the accounting error.
// An apply failure is terminal, so that fallback cannot append a duplicate.
func (m *Manager) SettleAndFinalize(ctx context.Context, attempt Attempt, settlement Settlement, outcome string) error {
	eventID, err := id.New("evt")
	if err != nil {
		return err
	}
	settled, err := m.settlementEvent(eventID, attempt, settlement)
	if err != nil {
		return err
	}
	final, err := m.finalizationEvent(attempt.Request(), outcome)
	if err != nil {
		// Failure to mint a finalization ID must not drop billable usage.
		return errors.Join(err, m.appendApply(ctx, settled))
	}
	if err := m.applyFailure(); err != nil {
		return err
	}
	unlock := m.lockTransition(settled)
	defer unlock()
	if err := m.state.CheckTransition(settled, true); err != nil {
		return err
	}
	release, err := m.holdSettlement(settled)
	if err != nil {
		return err
	}
	defer release()
	first, last, err := m.log.AppendSettlementAndFinalization(ctx, settled, final)
	if err != nil {
		return err
	}
	if _, err := m.applyDurable(settled, first); err != nil {
		return err
	}
	if _, err := m.applyDurable(final, last); err != nil {
		return err
	}
	return nil
}

func (m *Manager) appendApply(ctx context.Context, event ledger.Event) error {
	_, err := m.appendApplyRecord(ctx, event)
	return err
}

// applyFailure reports the terminal apply error, if the state machine has hit
// one.
func (m *Manager) applyFailure() error {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	return m.applyErr
}

func (m *Manager) appendApplyRecord(ctx context.Context, event ledger.Event) (ledger.Record, error) {
	record, receipt, err := m.appendApplyLocal(ctx, event)
	if err != nil {
		return ledger.Record{}, err
	}
	// The local state must observe ReservationCreated/AttemptStarted before the
	// request waits for a Replica. Waiting inside the Ledger writer would hold
	// its lock and serialize unrelated appends behind network latency.
	if err := m.log.WaitConfirmed(ctx, receipt); err != nil {
		return ledger.Record{}, err
	}
	return record, nil
}

// Unrelated requests must be able to join the same disk batch. A striped
// lock held across fsync splits a burst on every hash collision. Keep one
// entry per active identity, counting waiters before releasing the map lock.
type transitionLocks struct {
	mu     sync.Mutex
	active map[string]*transitionLock
}

type transitionLock struct {
	mu    sync.Mutex
	users int
}

func (locks *transitionLocks) acquire(id string) func() {
	locks.mu.Lock()
	if locks.active == nil {
		locks.active = make(map[string]*transitionLock)
	}
	entry := locks.active[id]
	if entry == nil {
		entry = &transitionLock{}
		locks.active[id] = entry
	}
	entry.users++
	locks.mu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		locks.mu.Lock()
		entry.users--
		if entry.users == 0 {
			delete(locks.active, id)
		}
		locks.mu.Unlock()
	}
}

// Serialize only conflicting transitions through local durability. Never
// hold these locks while waiting for a replica or an upstream response.
func (m *Manager) lockTransition(e ledger.Event) func() {
	releaseRequest := m.requestLocks.acquire(e.RequestID)
	if e.Kind == ledger.EventReservationCreated {
		// Caller-supplied attempt IDs must also be unique across requests.
		releaseAttempt := m.reservationLocks.acquire(e.AttemptID)
		return func() { releaseAttempt(); releaseRequest() }
	}
	return releaseRequest
}

func (m *Manager) appendApplyLocal(ctx context.Context, event ledger.Event) (ledger.Record, ledger.AppendReceipt, error) {
	// A failed apply is terminal: the state machine advances in sequence order
	// and can never get past the event it choked on. Appending anyway would
	// fsync a record that will never be applied, and leave it in the log for
	// replay to choke on again at the next start — with a longer tail of
	// unappliable records behind it every time. Refuse before the write.
	if err := m.applyFailure(); err != nil {
		return ledger.Record{}, ledger.AppendReceipt{}, err
	}
	if event.Kind <= ledger.EventRequestFinalized {
		unlock := m.lockTransition(event)
		defer unlock()
		if err := m.state.CheckTransition(event, false); err != nil {
			return ledger.Record{}, ledger.AppendReceipt{}, err
		}
	}
	if event.Kind == ledger.EventAttemptSettled {
		release, err := m.holdSettlement(event)
		if err != nil {
			return ledger.Record{}, ledger.AppendReceipt{}, err
		}
		defer release()
	}
	receipt, err := m.log.AppendWithReceipt(ctx, event)
	if err != nil {
		return ledger.Record{}, ledger.AppendReceipt{}, err
	}
	record, err := m.applyDurable(event, receipt.Watermark)
	return record, receipt, err
}

// Preserve the same ordering, observers and terminal failure latch for
// every frame, including the two that can share a durability barrier.
func (m *Manager) applyDurable(event ledger.Event, wm ledger.Watermark) (ledger.Record, error) {
	record := ledger.Record{
		Generation: wm.Generation,
		Sequence:   wm.Sequence,
		Offset:     wm.Offset,
		Event:      event,
	}
	m.applyMu.Lock()
	for m.applyErr == nil && m.state.Watermark().Sequence+1 < record.Sequence {
		ch, exists := m.applyWaiters[record.Sequence]
		if !exists {
			ch = make(chan struct{})
			m.applyWaiters[record.Sequence] = ch
		}
		m.applyMu.Unlock()
		<-ch
		m.applyMu.Lock()
	}
	if m.applyErr != nil {
		err := m.applyErr
		m.applyMu.Unlock()
		return ledger.Record{}, err
	}
	if err := m.state.Apply(record); err != nil {
		m.applyErr = fmt.Errorf("apply durable accounting event: %w", err)
		for seq, ch := range m.applyWaiters {
			close(ch)
			delete(m.applyWaiters, seq)
		}
		m.applyMu.Unlock()
		// Accounting is the gateway's fail-closed gate, and it reads the
		// ledger's status. Leaving that healthy while this manager can no
		// longer apply anything would give two answers to one question.
		m.log.Status().MarkUnavailable()
		return ledger.Record{}, fmt.Errorf("apply durable accounting event: %w", err)
	}
	m.observerMu.RLock()
	var observers []func(ledger.Record)
	if len(m.observers) > 0 {
		observers = slices.Clone(m.observers)
	}
	m.observerMu.RUnlock()
	for _, observer := range observers {
		observer(record)
	}
	if next, ok := m.applyWaiters[record.Sequence+1]; ok {
		delete(m.applyWaiters, record.Sequence+1)
		close(next)
	}
	m.applyMu.Unlock()
	if event.CompleteResourceRequest || event.Kind == ledger.EventRequestFinalized {
		m.openRequests.release(event.RequestID)
	}
	return record, nil
}

// billedTokens is the split the settlement is priced on. Every tier is
// reported by the provider (or, for a recovered attempt, assigned
// conservatively) and none of them is re-derived here.
func (s Settlement) billedTokens() domain.BilledTokens {
	return domain.BilledTokens{
		Input:          s.ProviderInputTokens,
		CachedInput:    s.ProviderCachedInputTokens,
		CacheWrite:     s.ProviderCacheWriteInputTokens,
		CacheWriteLong: s.ProviderCacheWriteLongInputTokens,
		Output:         s.ProviderOutputTokens + s.VideoSeconds,
	}
}

func multiplyDivideCeil(left, right, divisor int64) (int64, error) {
	if left == 0 || right == 0 {
		return 0, nil
	}
	if left > math.MaxInt64/right {
		return 0, errors.New("accounting integer overflow")
	}
	product := left * right
	quotient := product / divisor
	if product%divisor != 0 {
		quotient++
	}
	return quotient, nil
}

func checkedAdd(left, right int64) (int64, error) {
	if right > 0 && left > math.MaxInt64-right {
		return 0, errors.New("accounting integer overflow")
	}
	return left + right, nil
}
