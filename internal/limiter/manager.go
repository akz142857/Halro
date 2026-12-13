package limiter

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/akz142857/Halro/internal/domain"
)

var (
	ErrRPM = errors.New("requests per minute limit exceeded")
	ErrTPM = errors.New("tokens per minute limit exceeded")
	// ErrTPMRequestTooLarge wraps ErrTPM and indicates that a single request's
	// estimated token volume exceeds project.TPM, so waiting for bucket refill
	// can never admit it (the bucket is capped at project.TPM).
	ErrTPMRequestTooLarge = fmt.Errorf("%w: request exceeds project TPM ceiling", ErrTPM)
	ErrConcurrency        = errors.New("concurrency limit exceeded")
)

type Error struct {
	Kind       error
	RetryAfter time.Duration
}

func (e *Error) Error() string { return e.Kind.Error() }
func (e *Error) Unwrap() error { return e.Kind }

type bucket struct {
	tokens float64
	last   time.Time
	limit  int64
}

type projectState struct {
	mu          sync.Mutex
	rpm         bucket
	tpm         bucket
	concurrency int64
}

type Manager struct {
	projects sync.Map
}

type Lease struct {
	releaseOnce   sync.Once
	reconcileOnce sync.Once
	release       func()
	reconcile     func(int64, time.Time)
}

func New() *Manager {
	return &Manager{}
}

// gates names which admission decisions a call is making. The synchronous path
// makes all of them at once; a deferred submission charges the request slot when
// the caller asks, and the worker charges the execution slots when it is about
// to call the upstream. They are flags on one locked decision rather than two
// public calls composed by the caller, because composing them would take the
// lock twice and charge RPM twice.
type gates struct {
	request   bool
	execution bool
}

// Acquire atomically applies RPM, TPM, and concurrency admission. Zero limits
// are unlimited. Rate tokens are consumed on admission; concurrency is released
// exactly once through the returned lease.
func (m *Manager) Acquire(project domain.Project, estimatedTokens int64, now time.Time) (*Lease, error) {
	return m.admit(project, estimatedTokens, now, gates{request: true, execution: true})
}

// AcquireRequestSlot charges one RPM slot and nothing else.
//
// A deferred submission is a request — it arrived, it was authenticated, it was
// answered — so it consumes the per-minute request allowance the way any other
// request does; leaving it uncharged would make deferred submission a way around
// a Project's RPM ceiling. It deliberately takes no concurrency slot: that limit
// counts upstream calls in flight, and a queued request is not one. Charging it
// here would cap the queue at MaxConcurrency, so a Project allowing five
// concurrent calls could not queue a sixth, which is the opposite of what a
// queue is for.
func (m *Manager) AcquireRequestSlot(project domain.Project, now time.Time) error {
	_, err := m.admit(project, 0, now, gates{request: true})
	return err
}

// AcquireExecutionSlot charges TPM and a concurrency slot for work that is about
// to reach the upstream, for a request whose RPM slot was charged earlier. The
// lease behaves exactly as Acquire's: released once, reconciled once.
func (m *Manager) AcquireExecutionSlot(project domain.Project, estimatedTokens int64, now time.Time) (*Lease, error) {
	return m.admit(project, estimatedTokens, now, gates{execution: true})
}

func (m *Manager) admit(project domain.Project, estimatedTokens int64, now time.Time, want gates) (*Lease, error) {
	if estimatedTokens < 0 {
		return nil, errors.New("estimated tokens cannot be negative")
	}
	value, ok := m.projects.Load(project.ID)
	if !ok {
		value, _ = m.projects.LoadOrStore(project.ID, &projectState{})
	}
	state := value.(*projectState)
	state.mu.Lock()
	defer state.mu.Unlock()
	if want.request {
		refill(&state.rpm, project.RPM, now)
	}
	if want.execution {
		refill(&state.tpm, project.TPM, now)
		if project.MaxConcurrency > 0 && state.concurrency >= project.MaxConcurrency {
			return nil, &Error{Kind: ErrConcurrency, RetryAfter: time.Second}
		}
	}
	if want.request && project.RPM > 0 && state.rpm.tokens < 1 {
		return nil, &Error{
			Kind: ErrRPM, RetryAfter: refillWait(1-state.rpm.tokens, project.RPM),
		}
	}
	if want.execution && project.TPM > 0 && estimatedTokens > project.TPM {
		return nil, &Error{Kind: ErrTPMRequestTooLarge}
	}
	if want.execution && project.TPM > 0 && state.tpm.tokens < float64(estimatedTokens) {
		return nil, &Error{
			Kind: ErrTPM,
			RetryAfter: refillWait(
				float64(estimatedTokens)-state.tpm.tokens, project.TPM,
			),
		}
	}
	if want.request && project.RPM > 0 {
		state.rpm.tokens--
	}
	if !want.execution {
		return nil, nil
	}
	if project.TPM > 0 {
		state.tpm.tokens -= float64(estimatedTokens)
	}
	state.concurrency++
	return &Lease{release: func() {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.concurrency > 0 {
			state.concurrency--
		}
	}, reconcile: func(actualTokens int64, reconciledAt time.Time) {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.tpm.limit <= 0 {
			return
		}
		limit := state.tpm.limit
		refill(&state.tpm, limit, reconciledAt)
		delta := estimatedTokens - actualTokens
		state.tpm.tokens += float64(delta)
		if state.tpm.tokens > float64(limit) {
			state.tpm.tokens = float64(limit)
		}
	}}, nil
}

func refillWait(missing float64, perMinute int64) time.Duration {
	if missing <= 0 || perMinute <= 0 {
		return 0
	}
	seconds := missing * 60 / float64(perMinute)
	wait := time.Duration(seconds * float64(time.Second))
	if wait < time.Millisecond {
		return time.Millisecond
	}
	return wait
}

func (l *Lease) Release() {
	if l == nil {
		return
	}
	l.releaseOnce.Do(l.release)
}

// Reconcile replaces the admission estimate with actual Provider usage. A
// lower actual value refunds only unused capacity and never exceeds the bucket
// cap; a higher value creates debt that must refill before future admission.
func (l *Lease) Reconcile(actualTokens int64, now time.Time) error {
	if l == nil {
		return nil
	}
	if actualTokens < 0 {
		return errors.New("actual tokens cannot be negative")
	}
	l.reconcileOnce.Do(func() { l.reconcile(actualTokens, now) })
	return nil
}

func refill(value *bucket, limit int64, now time.Time) {
	// Admission and reconciliation sample the clock before taking the lock.
	// Never accrue the same interval twice, including on a late settlement.
	if now.Before(value.last) {
		now = value.last
	}
	if limit <= 0 {
		value.limit = limit
		value.tokens = 0
		value.last = now
		return
	}
	if value.last.IsZero() {
		value.limit = limit
		value.tokens = float64(limit)
		value.last = now
		return
	}
	elapsed := now.Sub(value.last).Seconds()
	oldLimit := value.limit
	rateLimit := oldLimit
	if rateLimit <= 0 {
		rateLimit = limit
	}
	value.tokens += elapsed * float64(rateLimit) / 60
	// Raising a limit grants the added headroom when the bucket is non-negative,
	// but never forgives negative overage debt accrued prior to the limit edit.
	if limit > oldLimit && oldLimit > 0 && value.tokens >= 0 {
		value.tokens += float64(limit - oldLimit)
	}
	value.limit = limit
	if value.tokens > float64(limit) {
		value.tokens = float64(limit)
	}
	value.last = now
}
