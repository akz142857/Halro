package tokenguard

import (
	"encoding/json"
	"errors"
	"maps"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akz142857/Halro/internal/domain"
)

type Status string

const (
	StatusNormal             Status = "normal"
	StatusSuspicious         Status = "suspicious"
	StatusTemporarilyBlocked Status = "temporarily_blocked"
)

// ReasonPolicyUnavailable marks a refusal caused by the live snapshot not
// holding the policy the Project names, as opposed to a limit being hit.
const ReasonPolicyUnavailable = "token guard policy is unavailable"

type Input struct {
	PolicyID               string
	ProjectID              string
	KeyID                  string
	EstimatedTokens        int64
	EstimatedCostMicrosUSD int64
	Concurrency            int64
	SourceHash             [32]byte
	HasSource              bool
	Now                    time.Time
}

type Decision struct {
	Allowed   bool
	Status    Status
	Reason    string
	ExpiresAt time.Time
}

type PreviewWindow struct {
	Requests      int64 `json:"requests"`
	Tokens        int64 `json:"tokens"`
	CostMicrosUSD int64 `json:"cost_micros_usd"`
	Errors        int64 `json:"errors"`
	UniqueIPs     int64 `json:"unique_ips"`
}

type PreviewResult struct {
	Violated bool   `json:"violated"`
	Reason   string `json:"reason,omitempty"`
	Action   string `json:"action"`
}

func Preview(policy domain.TokenGuardPolicy, input Input, window PreviewWindow) (PreviewResult, error) {
	if err := policy.Validate(); err != nil {
		return PreviewResult{}, err
	}
	stats := windowStats{
		requests: window.Requests, tokens: window.Tokens, cost: window.CostMicrosUSD,
		errors: window.Errors, sources: window.UniqueIPs, sourceSet: make(map[[32]byte]struct{}),
	}
	if input.HasSource && window.UniqueIPs > 0 {
		stats.sourceSet[input.SourceHash] = struct{}{}
	}
	reason := violationReason(policy, input, stats)
	return PreviewResult{Violated: reason != "", Reason: reason, Action: policy.Action}, nil
}

type Event struct {
	Type      string    `json:"type"`
	Severity  string    `json:"severity"`
	DedupKey  string    `json:"dedup_key"`
	ProjectID string    `json:"project_id"`
	KeyID     string    `json:"key_id"`
	Reason    string    `json:"reason"`
	Status    Status    `json:"status"`
	Timestamp time.Time `json:"timestamp"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

type bucket struct {
	start            time.Time
	requests         int64
	tokens           int64
	cost             int64
	errors           int64
	sources          map[[32]byte]struct{}
	baselineRequests int64
	baselineTokens   int64
	baselineCost     int64
	baselineTainted  bool
}

type subject struct {
	mu             sync.Mutex
	policyID       string
	policyRevision uint64
	projectID      string
	keyID          string
	status         Status
	violations     int64
	lastViolation  time.Time
	// violationEpoch advances whenever violations is reset rather than
	// counted, so a retraction can tell whether the count it raised is still
	// the one it is subtracting from.
	violationEpoch uint64
	blockedUntil   time.Time
	buckets        map[int64]*bucket
	lastEvent      map[string]time.Time
	baseline       ewmaBaseline
	inFlight       int64
	lastSeen       time.Time
}

type ewmaBaseline struct {
	StartedAt        time.Time `json:"started_at"`
	WindowStart      time.Time `json:"window_start"`
	Samples          int64     `json:"samples"`
	RPM              float64   `json:"rpm"`
	TPM              float64   `json:"tpm"`
	TokensPerRequest float64   `json:"tokens_per_request"`
	CostPerMinute    float64   `json:"cost_per_minute"`
	Initialized      bool      `json:"initialized"`
	FrozenUntil      time.Time `json:"frozen_until,omitempty"`
}

type baselineCheckpoint struct {
	PolicyID       string       `json:"policy_id"`
	PolicyRevision uint64       `json:"policy_revision"`
	ProjectID      string       `json:"project_id"`
	KeyID          string       `json:"key_id"`
	Baseline       ewmaBaseline `json:"baseline"`
	Status         Status       `json:"status,omitempty"`
	Violations     int64        `json:"violations,omitempty"`
	LastViolation  time.Time    `json:"last_violation,omitempty"`
	BlockedUntil   time.Time    `json:"blocked_until,omitempty"`
}

type managerCheckpoint struct {
	Version  int                  `json:"version"`
	Subjects []baselineCheckpoint `json:"subjects"`
}

const managerCheckpointVersion = 2

const defaultSubjectIdleTTL = 2 * time.Hour

type Manager struct {
	metadataMu     sync.RWMutex
	policies       map[string]domain.TokenGuardPolicy
	subjects       map[string]*subject
	events         chan Event
	droppedEvents  atomic.Uint64
	subjectCreates atomic.Uint64
	// now is the clock the checkpoint paths read. Admission takes its time from
	// the caller, but restore decides whether a persisted block has expired, and
	// that decision was unreachable from a test.
	now func() time.Time
}

func New(policies []domain.TokenGuardPolicy) (*Manager, error) {
	return NewWithClock(policies, nil)
}

// NewWithClock builds a Manager reading the supplied clock. Nil selects time.Now.
func NewWithClock(policies []domain.TokenGuardPolicy, now func() time.Time) (*Manager, error) {
	if now == nil {
		now = time.Now
	}
	manager := &Manager{
		policies: make(map[string]domain.TokenGuardPolicy),
		subjects: make(map[string]*subject),
		events:   make(chan Event, 256),
		now:      now,
	}
	if err := manager.ReplacePolicies(policies); err != nil {
		return nil, err
	}
	return manager, nil
}

func (m *Manager) ReplacePolicies(policies []domain.TokenGuardPolicy) error {
	next := make(map[string]domain.TokenGuardPolicy, len(policies))
	for _, policy := range policies {
		if policy.DeletedAt != nil || !policy.Enabled {
			continue
		}
		if err := policy.Validate(); err != nil {
			return err
		}
		if _, exists := next[policy.ID]; exists {
			return errors.New("duplicate token guard policy id")
		}
		next[policy.ID] = policy
	}
	m.metadataMu.Lock()
	m.policies = next
	for key, current := range m.subjects {
		policy, exists := next[current.policyID]
		if !exists || policy.Revision != current.policyRevision {
			delete(m.subjects, key)
		}
	}
	m.metadataMu.Unlock()
	return nil
}

func (m *Manager) Events() <-chan Event {
	return m.events
}

func (m *Manager) DroppedEvents() uint64 { return m.droppedEvents.Load() }

// Lease represents one request counted atomically against a Token Guard
// concurrency threshold. Release is idempotent.
type Lease struct {
	current      *subject
	policyID     string
	policyRev    uint64
	bucketStart  int64
	admittedCost int64
	sample       admittedSample
	once         sync.Once
}

// admittedSample is what one admission added to its subject, kept so Retract
// can take it back: the bucket counters it raised, and whether it raised a
// violation and in which epoch of the subject's violation count.
type admittedSample struct {
	tokens           int64
	baselineEligible bool
	raisedViolation  bool
	violationEpoch   uint64
}

func (l *Lease) Release() {
	if l == nil || l.current == nil {
		return
	}
	l.once.Do(func() {
		l.current.mu.Lock()
		if l.current.inFlight > 0 {
			l.current.inFlight--
		}
		l.current.mu.Unlock()
	})
}

// Retract releases the lease and takes back what its admission counted, for a
// request that was refused before it was recorded anywhere and will be tried
// again by Halro itself — a deferred request returned to its queue. Release
// alone would leave the sample in the window, so every return to the queue
// would count the same submission once more and a strict policy would block a
// key for traffic it never sent.
//
// The violation this admission raised, if any, is subtracted from the count —
// one, not a restored snapshot, so overlapping retractions each take back only
// their own — and only while the count is still the one it was added to: once a
// cooldown or an expired block has reset it, there is nothing of this
// admission's left in it. A count back at zero leaves the key normal. Events
// already emitted are not recalled: they reported what was observed at the
// time.
func (l *Lease) Retract() {
	if l == nil || l.current == nil {
		return
	}
	l.once.Do(func() {
		current := l.current
		current.mu.Lock()
		defer current.mu.Unlock()
		if current.inFlight > 0 {
			current.inFlight--
		}
		if value := current.buckets[l.bucketStart]; value != nil {
			value.requests = max(0, value.requests-1)
			value.tokens = max(0, value.tokens-l.sample.tokens)
			value.cost = max(0, value.cost-l.admittedCost)
			if l.sample.baselineEligible {
				value.baselineRequests = max(0, value.baselineRequests-1)
				value.baselineTokens = max(0, value.baselineTokens-l.sample.tokens)
				value.baselineCost = max(0, value.baselineCost-l.admittedCost)
			}
		}
		if l.sample.raisedViolation && current.violationEpoch == l.sample.violationEpoch && current.violations > 0 {
			current.violations--
			if current.violations == 0 && current.status == StatusSuspicious {
				current.status = StatusNormal
			}
		}
	})
}

func (m *Manager) HasPolicy(id string) bool {
	m.metadataMu.RLock()
	defer m.metadataMu.RUnlock()
	_, ok := m.policies[id]
	return ok
}

func (m *Manager) HasCostDimension(id string) bool {
	m.metadataMu.RLock()
	defer m.metadataMu.RUnlock()
	policy, ok := m.policies[id]
	return ok && (policy.CostMicrosPerMinute > 0 ||
		(policy.EWMAEnabled && policy.EWMAAbsoluteCostMicrosPerMinute > 0))
}

// RecheckCost raises the cost recorded for an already-admitted request when a
// later Attempt selects a newer price. Non-cost dimensions and concurrency are
// deliberately not acquired twice. A newly exceeded cost guard fails before
// provider I/O.
func (m *Manager) RecheckCost(lease *Lease, estimatedCostMicrosUSD int64, now time.Time) Decision {
	if lease == nil || lease.current == nil || estimatedCostMicrosUSD <= lease.admittedCost {
		return Decision{Allowed: true, Status: StatusNormal}
	}
	m.metadataMu.RLock()
	policy, ok := m.policies[lease.policyID]
	m.metadataMu.RUnlock()
	if !ok || policy.Revision != lease.policyRev {
		return Decision{Allowed: false, Status: StatusSuspicious, Reason: "token_guard_policy_changed"}
	}
	current := lease.current
	current.mu.Lock()
	defer current.mu.Unlock()
	if now.IsZero() {
		now = time.Now()
	}
	m.expireBuckets(current, now)
	delta := estimatedCostMicrosUSD - lease.admittedCost
	stats := aggregate(current, now.Add(-time.Minute))
	reason := ""
	status := current.status
	if exceedsLimit(stats.cost, delta, policy.CostMicrosPerMinute) {
		reason = "cost_per_minute"
		if policy.Action == "temporary_block" {
			return Decision{Allowed: false, Status: StatusSuspicious, Reason: reason}
		}
	} else if policy.EWMAEnabled && current.baseline.Initialized &&
		(current.baseline.FrozenUntil.IsZero() || !now.Before(current.baseline.FrozenUntil)) &&
		exceedsLimit(stats.cost, delta, policy.EWMAAbsoluteCostMicrosPerMinute) &&
		float64(stats.cost)+float64(delta) > current.baseline.CostPerMinute*policy.EWMAMultiplier {
		// EWMA anomaly detection is detect-only by contract, matching Admit.
		reason = "ewma_cost_per_minute"
		status = StatusSuspicious
	}
	if bucket := current.buckets[lease.bucketStart]; bucket != nil {
		bucket.cost = saturatingAdd(bucket.cost, delta)
		if bucket.baselineRequests > 0 && !bucket.baselineTainted {
			bucket.baselineCost = saturatingAdd(bucket.baselineCost, delta)
		}
	}
	lease.admittedCost = estimatedCostMicrosUSD
	return Decision{Allowed: true, Status: status, Reason: reason}
}

func (m *Manager) Admit(input Input) Decision {
	decision, _ := m.admit(input, false)
	return decision
}

// Acquire evaluates admission and atomically holds a concurrency slot for an
// allowed request until the returned lease is released.
func (m *Manager) Acquire(input Input) (Decision, *Lease) { return m.admit(input, true) }

func (m *Manager) admit(input Input, holdConcurrency bool) (Decision, *Lease) {
	if input.Now.IsZero() {
		input.Now = time.Now()
	}
	m.metadataMu.RLock()
	policy, ok := m.policies[input.PolicyID]
	if !ok {
		m.metadataMu.RUnlock()
		// An empty ID means the Project has no policy. A named policy that is
		// not in the live snapshot is a different thing: admitting
		// unconditionally would run none of the limits the Project is supposed
		// to be under, while reporting a normal decision.
		if input.PolicyID == "" {
			return Decision{Allowed: true, Status: StatusNormal}, nil
		}
		return Decision{Allowed: false, Status: StatusNormal, Reason: ReasonPolicyUnavailable}, nil
	}
	key := input.ProjectID + ":" + input.KeyID
	current := m.subjects[key]
	m.metadataMu.RUnlock()
	if current == nil || current.policyID != policy.ID || current.policyRevision != policy.Revision {
		m.metadataMu.Lock()
		policy, ok = m.policies[input.PolicyID]
		if !ok {
			m.metadataMu.Unlock()
			if input.PolicyID == "" {
				return Decision{Allowed: true, Status: StatusNormal}, nil
			}
			return Decision{Allowed: false, Status: StatusNormal, Reason: ReasonPolicyUnavailable}, nil
		}
		current = m.subjects[key]
		if current == nil || current.policyID != policy.ID || current.policyRevision != policy.Revision {
			if m.subjectCreates.Add(1)%1024 == 0 {
				m.pruneIdleLocked(input.Now, defaultSubjectIdleTTL)
			}
			current = &subject{
				policyID: policy.ID, policyRevision: policy.Revision,
				projectID: input.ProjectID, keyID: input.KeyID,
				status: StatusNormal, buckets: make(map[int64]*bucket),
				lastEvent: make(map[string]time.Time), lastSeen: input.Now,
			}
			m.subjects[key] = current
		}
		m.metadataMu.Unlock()
	}
	current.mu.Lock()
	defer current.mu.Unlock()
	current.lastSeen = input.Now
	if holdConcurrency {
		input.Concurrency = saturatingAdd(current.inFlight, 1)
	}
	m.expireBuckets(current, input.Now)
	ewmaReason := m.advanceEWMA(current, policy, input.Now)
	if current.status == StatusTemporarilyBlocked {
		if input.Now.Before(current.blockedUntil) {
			return Decision{
				Allowed: false, Status: current.status, Reason: "temporary_block",
				ExpiresAt: current.blockedUntil,
			}, nil
		}
		current.status = StatusNormal
		current.violations = 0
		current.violationEpoch++
		current.blockedUntil = time.Time{}
		m.emit(current, policy, input, "token_guard_recovered", "info", "block_expired")
	}
	before := admittedSample{tokens: input.EstimatedTokens}
	stats := aggregate(current, input.Now.Add(-time.Minute))
	reason := violationReason(policy, input, stats)
	if reason != "" {
		switch policy.Action {
		case "temporary_block":
			if current.lastViolation.IsZero() || input.Now.Sub(current.lastViolation) > policy.Cooldown {
				current.violations = 1
				current.violationEpoch++
			} else {
				current.violations++
			}
			current.lastViolation = input.Now
			before.raisedViolation = true
			minimum := policy.MinimumSamples
			if minimum < 2 {
				minimum = 2
			}
			if current.violations >= policy.ViolationsBeforeBlock && stats.requests+1 >= minimum {
				current.status = StatusTemporarilyBlocked
				current.blockedUntil = input.Now.Add(policy.BlockTTL)
				m.emit(current, policy, input, "token_guard_blocked", "critical", reason)
				return Decision{
					Allowed: false, Status: current.status, Reason: reason,
					ExpiresAt: current.blockedUntil,
				}, nil
			}
			current.status = StatusSuspicious
			m.emit(current, policy, input, "token_guard_suspicious", "warning", reason)
		case "alert":
			m.emit(current, policy, input, "token_guard_alert", "warning", reason)
		case "observe":
			m.emit(current, policy, input, "token_guard_observed", "info", reason)
		}
	} else if current.status == StatusSuspicious &&
		!current.lastViolation.IsZero() && input.Now.Sub(current.lastViolation) > policy.Cooldown {
		current.status = StatusNormal
		current.violations = 0
		current.violationEpoch++
	}
	if reason == "" && ewmaReason != "" {
		current.baseline.FrozenUntil = input.Now.Add(policy.EWMACooldown)
		m.emitWithStatus(current, input, "token_guard_ewma_detected", "warning", ewmaReason, StatusSuspicious, policy.EWMACooldown, current.baseline.FrozenUntil)
		recordAccepted(current, input, false)
		if holdConcurrency {
			current.inFlight++
		}
		return Decision{Allowed: true, Status: StatusSuspicious, Reason: ewmaReason}, leaseFor(current, policy, input, holdConcurrency, before)
	}
	before.baselineEligible = reason == "" && (current.baseline.FrozenUntil.IsZero() || !input.Now.Before(current.baseline.FrozenUntil))
	recordAccepted(current, input, before.baselineEligible)
	if holdConcurrency {
		current.inFlight++
	}
	return Decision{Allowed: true, Status: current.status, Reason: reason}, leaseFor(current, policy, input, holdConcurrency, before)
}

func leaseFor(current *subject, policy domain.TokenGuardPolicy, input Input, held bool, sample admittedSample) *Lease {
	if !held {
		return nil
	}
	sample.violationEpoch = current.violationEpoch
	return &Lease{
		current: current, policyID: policy.ID, policyRev: policy.Revision,
		bucketStart: input.Now.Truncate(10 * time.Second).Unix(), admittedCost: input.EstimatedCostMicrosUSD,
		sample: sample,
	}
}

func (m *Manager) MarshalCheckpoint() ([]byte, error) {
	now := m.now()
	m.metadataMu.RLock()
	subjects := make([]*subject, 0, len(m.subjects))
	for _, current := range m.subjects {
		subjects = append(subjects, current)
	}
	policies := maps.Clone(m.policies)
	m.metadataMu.RUnlock()
	items := make([]baselineCheckpoint, 0, len(subjects))
	for _, current := range subjects {
		current.mu.Lock()
		policy, ok := policies[current.policyID]
		if !ok {
			current.mu.Unlock()
			continue
		}
		baselineEligible := policy.EWMAEnabled && current.baseline.Initialized
		runtimeEligible := current.status == StatusTemporarilyBlocked && now.Before(current.blockedUntil)
		if !runtimeEligible && current.violations > 0 && !current.lastViolation.IsZero() {
			runtimeEligible = now.Sub(current.lastViolation) <= policy.Cooldown
		}
		if !baselineEligible && !runtimeEligible {
			current.mu.Unlock()
			continue
		}
		items = append(items, baselineCheckpoint{
			PolicyID: current.policyID, PolicyRevision: current.policyRevision,
			ProjectID: current.projectID, KeyID: current.keyID, Baseline: current.baseline,
			Status: current.status, Violations: current.violations,
			LastViolation: current.lastViolation, BlockedUntil: current.blockedUntil,
		})
		current.mu.Unlock()
	}
	sort.Slice(items, func(left, right int) bool {
		if items[left].ProjectID != items[right].ProjectID {
			return items[left].ProjectID < items[right].ProjectID
		}
		return items[left].KeyID < items[right].KeyID
	})
	return json.Marshal(managerCheckpoint{Version: managerCheckpointVersion, Subjects: items})
}

func (m *Manager) RestoreCheckpoint(payload []byte) error {
	if len(payload) == 0 {
		return nil
	}
	var saved managerCheckpoint
	if err := json.Unmarshal(payload, &saved); err != nil {
		return errors.New("decode Token Guard checkpoint")
	}
	if (saved.Version != 1 && saved.Version != managerCheckpointVersion) || len(saved.Subjects) > 1_000_000 {
		return errors.New("unsupported Token Guard checkpoint")
	}
	m.metadataMu.Lock()
	defer m.metadataMu.Unlock()
	next := make(map[string]*subject, len(saved.Subjects))
	for _, item := range saved.Subjects {
		if item.ProjectID == "" || item.KeyID == "" || item.PolicyID == "" {
			return errors.New("invalid Token Guard checkpoint")
		}
		policy, ok := m.policies[item.PolicyID]
		if !ok || policy.Revision != item.PolicyRevision || (saved.Version == 1 && !policy.EWMAEnabled) {
			continue
		}
		if item.Baseline.Initialized && (!validBaseline(item.Baseline) ||
			item.Baseline.StartedAt.After(item.Baseline.WindowStart.Add(policy.EWMAEvaluationWindow)) ||
			(!item.Baseline.FrozenUntil.IsZero() &&
				item.Baseline.FrozenUntil.After(item.Baseline.WindowStart.Add(policy.EWMAEvaluationWindow+policy.EWMACooldown)))) {
			return errors.New("invalid Token Guard checkpoint timeline")
		}
		if saved.Version == 1 && !item.Baseline.Initialized {
			return errors.New("invalid Token Guard checkpoint")
		}
		status, violations, lastViolation, blockedUntil := StatusNormal, int64(0), time.Time{}, time.Time{}
		if saved.Version == managerCheckpointVersion {
			if item.Violations < 0 || (item.Status != "" && item.Status != StatusNormal && item.Status != StatusSuspicious && item.Status != StatusTemporarilyBlocked) {
				return errors.New("invalid Token Guard checkpoint runtime state")
			}
			now := m.now()
			runtimePresent := item.Violations > 0 || item.Status == StatusSuspicious || item.Status == StatusTemporarilyBlocked ||
				!item.LastViolation.IsZero() || !item.BlockedUntil.IsZero()
			if !item.Baseline.Initialized && !runtimePresent {
				return errors.New("empty Token Guard checkpoint subject")
			}
			if !item.LastViolation.IsZero() && item.LastViolation.After(now.Add(time.Minute)) {
				return errors.New("invalid Token Guard checkpoint violation time")
			}
			if item.Status == StatusTemporarilyBlocked && (item.Violations == 0 || item.LastViolation.IsZero() ||
				item.BlockedUntil.IsZero() || item.BlockedUntil.Before(item.LastViolation) ||
				item.BlockedUntil.After(item.LastViolation.Add(policy.BlockTTL))) {
				return errors.New("invalid Token Guard checkpoint block")
			}
			if item.Status == StatusTemporarilyBlocked && now.Before(item.BlockedUntil) {
				status, violations, lastViolation, blockedUntil = item.Status, item.Violations, item.LastViolation, item.BlockedUntil
			} else if item.Violations > 0 && !item.LastViolation.IsZero() && now.Sub(item.LastViolation) <= policy.Cooldown {
				status, violations, lastViolation = StatusSuspicious, item.Violations, item.LastViolation
			}
		}
		key := item.ProjectID + ":" + item.KeyID
		if _, duplicate := next[key]; duplicate {
			return errors.New("duplicate Token Guard checkpoint subject")
		}
		next[key] = &subject{
			policyID: item.PolicyID, policyRevision: item.PolicyRevision,
			projectID: item.ProjectID, keyID: item.KeyID,
			status: status, violations: violations, lastViolation: lastViolation, blockedUntil: blockedUntil,
			buckets: make(map[int64]*bucket), lastEvent: make(map[string]time.Time), baseline: item.Baseline,
			lastSeen: m.now(),
		}
	}
	for key, current := range next {
		m.subjects[key] = current
	}
	return nil
}

type ewmaWindow struct {
	requests         int64
	rpm              float64
	tpm              float64
	tokensPerRequest float64
	costPerMinute    float64
	tainted          bool
}

func (m *Manager) advanceEWMA(current *subject, policy domain.TokenGuardPolicy, now time.Time) string {
	if !policy.EWMAEnabled {
		return ""
	}
	window := policy.EWMAEvaluationWindow
	currentStart := now.Truncate(window)
	baseline := &current.baseline
	if baseline.WindowStart.IsZero() {
		baseline.WindowStart = currentStart
		baseline.StartedAt = now
		return ""
	}
	// Buckets retain one hour. After a longer idle/restart gap there is no
	// trustworthy suffix to evaluate, while the persisted baseline remains safe.
	if baseline.WindowStart.Before(currentStart.Add(-time.Hour)) {
		baseline.WindowStart = currentStart
		return ""
	}
	var detected string
	for start := baseline.WindowStart; start.Before(currentStart); start = start.Add(window) {
		metrics := ewmaWindowFor(current, start, start.Add(window), window)
		if metrics.requests == 0 {
			continue
		}
		if metrics.tainted {
			continue
		}
		reason := ewmaViolationReason(policy, *baseline, metrics, start.Add(window))
		if reason != "" {
			if detected == "" {
				detected = reason
			}
			continue // freeze the baseline for anomalous windows
		}
		updateEWMA(baseline, policy.EWMAAlpha, metrics)
	}
	baseline.WindowStart = currentStart
	return detected
}

func ewmaWindowFor(current *subject, start, end time.Time, duration time.Duration) ewmaWindow {
	var requests, tokens, cost int64
	result := ewmaWindow{}
	for _, value := range current.buckets {
		if value.start.Before(start) || !value.start.Before(end) {
			continue
		}
		requests = saturatingAdd(requests, value.baselineRequests)
		tokens = saturatingAdd(tokens, value.baselineTokens)
		cost = saturatingAdd(cost, value.baselineCost)
		if value.baselineTainted {
			result.tainted = true
		}
	}
	perMinute := float64(time.Minute) / float64(duration)
	result.requests = requests
	result.rpm = float64(requests) * perMinute
	result.tpm = float64(tokens) * perMinute
	result.costPerMinute = float64(cost) * perMinute
	if requests > 0 {
		result.tokensPerRequest = float64(tokens) / float64(requests)
	}
	return result
}

func ewmaViolationReason(policy domain.TokenGuardPolicy, baseline ewmaBaseline, current ewmaWindow, endedAt time.Time) string {
	if !baseline.Initialized || baseline.Samples < policy.EWMAMinimumSamples || endedAt.Sub(baseline.StartedAt) < policy.EWMAWarmup {
		return ""
	}
	multiplier := policy.EWMAMultiplier
	switch {
	case policy.EWMAAbsoluteRPM > 0 && current.rpm > float64(policy.EWMAAbsoluteRPM) && current.rpm > baseline.RPM*multiplier:
		return "ewma_rpm"
	case policy.EWMAAbsoluteTPM > 0 && current.tpm > float64(policy.EWMAAbsoluteTPM) && current.tpm > baseline.TPM*multiplier:
		return "ewma_tpm"
	case policy.EWMAAbsoluteTokensPerRequest > 0 && current.tokensPerRequest > policy.EWMAAbsoluteTokensPerRequest && current.tokensPerRequest > baseline.TokensPerRequest*multiplier:
		return "ewma_tokens_per_request"
	case policy.EWMAAbsoluteCostMicrosPerMinute > 0 && current.costPerMinute > float64(policy.EWMAAbsoluteCostMicrosPerMinute) && current.costPerMinute > baseline.CostPerMinute*multiplier:
		return "ewma_cost_rate"
	default:
		return ""
	}
}

func updateEWMA(baseline *ewmaBaseline, alpha float64, current ewmaWindow) {
	if !baseline.Initialized {
		baseline.RPM = current.rpm
		baseline.TPM = current.tpm
		baseline.TokensPerRequest = current.tokensPerRequest
		baseline.CostPerMinute = current.costPerMinute
		baseline.Initialized = true
	} else {
		baseline.RPM = alpha*current.rpm + (1-alpha)*baseline.RPM
		baseline.TPM = alpha*current.tpm + (1-alpha)*baseline.TPM
		baseline.TokensPerRequest = alpha*current.tokensPerRequest + (1-alpha)*baseline.TokensPerRequest
		baseline.CostPerMinute = alpha*current.costPerMinute + (1-alpha)*baseline.CostPerMinute
	}
	baseline.Samples = saturatingAdd(baseline.Samples, current.requests)
}

func validBaseline(value ewmaBaseline) bool {
	if !value.Initialized || value.StartedAt.IsZero() || value.WindowStart.IsZero() || value.Samples < 0 {
		return false
	}
	for _, metric := range []float64{value.RPM, value.TPM, value.TokensPerRequest, value.CostPerMinute} {
		if metric < 0 || math.IsNaN(metric) || math.IsInf(metric, 0) {
			return false
		}
	}
	return true
}

func (m *Manager) Complete(policyID, projectID, keyID string, now time.Time, failed bool) {
	if !failed {
		return
	}
	m.metadataMu.RLock()
	if _, exists := m.policies[policyID]; !exists {
		m.metadataMu.RUnlock()
		return
	}
	current := m.subjects[projectID+":"+keyID]
	m.metadataMu.RUnlock()
	if current == nil {
		return
	}
	current.mu.Lock()
	defer current.mu.Unlock()
	start := now.Truncate(10 * time.Second)
	value := current.buckets[start.Unix()]
	if value == nil {
		value = &bucket{start: start, sources: make(map[[32]byte]struct{})}
		current.buckets[start.Unix()] = value
	}
	value.errors = saturatingAdd(value.errors, 1)
}

func (m *Manager) Unblock(projectID, keyID string) {
	m.metadataMu.RLock()
	current := m.subjects[projectID+":"+keyID]
	m.metadataMu.RUnlock()
	if current != nil {
		current.mu.Lock()
		defer current.mu.Unlock()
		current.status = StatusNormal
		current.violations = 0
		current.violationEpoch++
		current.blockedUntil = time.Time{}
	}
}

func (m *Manager) UnblockProject(projectID string) int {
	m.metadataMu.RLock()
	var subjects []*subject
	for _, current := range m.subjects {
		if current.projectID == projectID {
			subjects = append(subjects, current)
		}
	}
	m.metadataMu.RUnlock()
	count := 0
	for _, current := range subjects {
		current.mu.Lock()
		if current.status == StatusNormal {
			current.mu.Unlock()
			continue
		}
		current.status = StatusNormal
		current.violations = 0
		current.violationEpoch++
		current.blockedUntil = time.Time{}
		count++
		current.mu.Unlock()
	}
	return count
}

// PruneIdle removes state only when it cannot affect enforcement: there are no
// requests in flight, no live block/violation sequence, and no retained bucket
// or initialized EWMA baseline. It is safe to call from maintenance or tests.
func (m *Manager) PruneIdle(now time.Time, idleTTL time.Duration) int {
	if idleTTL <= 0 {
		idleTTL = defaultSubjectIdleTTL
	}
	m.metadataMu.Lock()
	defer m.metadataMu.Unlock()
	return m.pruneIdleLocked(now, idleTTL)
}

func (m *Manager) pruneIdleLocked(now time.Time, idleTTL time.Duration) int {
	cutoff := now.Add(-idleTTL)
	// Subjects with an initialized EWMA baseline are kept longer than ephemeral
	// idle subjects so active tenants keep their learned baseline across quiet
	// periods, but still expire after 7 days of total inactivity so deleted or
	// churned keys cannot leak memory forever.
	baselineTTL := max(idleTTL*24, 7*24*time.Hour)
	baselineCutoff := now.Add(-baselineTTL)
	removed := 0
	for key, current := range m.subjects {
		current.mu.Lock()
		m.expireBuckets(current, now)
		noActiveState := current.inFlight == 0 && current.status != StatusTemporarilyBlocked && current.violations == 0 && len(current.buckets) == 0
		idle := noActiveState && ((!current.baseline.Initialized && !current.lastSeen.After(cutoff)) ||
			(current.baseline.Initialized && !current.lastSeen.After(baselineCutoff)))
		current.mu.Unlock()
		if idle {
			delete(m.subjects, key)
			removed++
		}
	}
	return removed
}

func (m *Manager) expireBuckets(current *subject, now time.Time) {
	cutoff := now.Add(-time.Hour).Unix()
	for key, value := range current.buckets {
		if value.start.Unix() < cutoff {
			delete(current.buckets, key)
		}
	}
}

func recordAccepted(current *subject, input Input, baselineEligible bool) {
	start := input.Now.Truncate(10 * time.Second)
	value := current.buckets[start.Unix()]
	if value == nil {
		value = &bucket{start: start}
		current.buckets[start.Unix()] = value
	}
	value.requests = saturatingAdd(value.requests, 1)
	value.tokens = saturatingAdd(value.tokens, input.EstimatedTokens)
	value.cost = saturatingAdd(value.cost, input.EstimatedCostMicrosUSD)
	if baselineEligible {
		value.baselineRequests = saturatingAdd(value.baselineRequests, 1)
		value.baselineTokens = saturatingAdd(value.baselineTokens, input.EstimatedTokens)
		value.baselineCost = saturatingAdd(value.baselineCost, input.EstimatedCostMicrosUSD)
	} else {
		value.baselineTainted = true
	}
	if input.HasSource {
		if value.sources == nil {
			value.sources = make(map[[32]byte]struct{}, 1)
		}
		value.sources[input.SourceHash] = struct{}{}
	}
}

type windowStats struct {
	requests  int64
	tokens    int64
	cost      int64
	errors    int64
	sources   int64
	sourceSet map[[32]byte]struct{}
}

func aggregate(current *subject, cutoff time.Time) windowStats {
	var result windowStats
	var sources map[[32]byte]struct{}
	for _, value := range current.buckets {
		if value.start.Before(cutoff) {
			continue
		}
		result.requests = saturatingAdd(result.requests, value.requests)
		result.tokens = saturatingAdd(result.tokens, value.tokens)
		result.cost = saturatingAdd(result.cost, value.cost)
		result.errors = saturatingAdd(result.errors, value.errors)
		if len(value.sources) > 0 {
			if sources == nil {
				sources = make(map[[32]byte]struct{}, len(value.sources))
			}
			for source := range value.sources {
				sources[source] = struct{}{}
			}
		}
	}
	result.sources = int64(len(sources))
	result.sourceSet = sources
	return result
}

func violationReason(policy domain.TokenGuardPolicy, input Input, stats windowStats) string {
	switch {
	case policy.RequestTokens > 0 && input.EstimatedTokens > policy.RequestTokens:
		return "request_tokens"
	case exceedsLimit(stats.tokens, input.EstimatedTokens, policy.TokensPerMinute):
		return "tokens_per_minute"
	case exceedsLimit(stats.cost, input.EstimatedCostMicrosUSD, policy.CostMicrosPerMinute):
		return "cost_per_minute"
	case policy.Concurrency > 0 && input.Concurrency > policy.Concurrency:
		return "concurrency"
	case policy.UniqueIPsPerMinute > 0 && input.HasSource &&
		uniqueSourceCount(stats, input.SourceHash) > policy.UniqueIPsPerMinute:
		return "unique_ip"
	case policy.ErrorRate > 0 && stats.requests >= policy.MinimumSamples &&
		stats.requests > 0 && float64(stats.errors)/float64(stats.requests) > policy.ErrorRate:
		return "error_rate"
	default:
		return ""
	}
}

// Admission counters and estimates are nonnegative. Compare against remaining
// headroom so the sum cannot overflow, even with the highest valid limit.
func exceedsLimit(used, additional, limit int64) bool {
	return limit > 0 && (additional > limit || used > limit-additional)
}

func uniqueSourceCount(stats windowStats, source [32]byte) int64 {
	if _, exists := stats.sourceSet[source]; exists {
		return stats.sources
	}
	return saturatingAdd(stats.sources, 1)
}

func saturatingAdd(left, right int64) int64 {
	if right > 0 && left > math.MaxInt64-right {
		return math.MaxInt64
	}
	if right < 0 && left < math.MinInt64-right {
		return math.MinInt64
	}
	return left + right
}

func (m *Manager) emit(
	current *subject,
	policy domain.TokenGuardPolicy,
	input Input,
	eventType, severity, reason string,
) {
	m.emitWithStatus(current, input, eventType, severity, reason, current.status, policy.Cooldown, current.blockedUntil)
}

func (m *Manager) emitWithStatus(
	current *subject,
	input Input,
	eventType, severity, reason string,
	status Status,
	cooldown time.Duration,
	expiresAt time.Time,
) {
	dedupKey := input.ProjectID + ":" + input.KeyID + ":" + reason + ":" + eventType
	if last := current.lastEvent[dedupKey]; !last.IsZero() && input.Now.Sub(last) < cooldown {
		return
	}
	current.lastEvent[dedupKey] = input.Now
	event := Event{
		Type: eventType, Severity: severity, DedupKey: dedupKey,
		ProjectID: input.ProjectID, KeyID: input.KeyID, Reason: reason,
		Status: status, Timestamp: input.Now, ExpiresAt: expiresAt,
	}
	select {
	case m.events <- event:
	default:
		m.droppedEvents.Add(1)
	}
}
