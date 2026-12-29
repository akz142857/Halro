package gateway

import (
	"context"
	"crypto/hmac"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akz142857/Halro/internal/anthropicapi"
	"github.com/akz142857/Halro/internal/auth"
	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/compatibility"
	anthropicwire "github.com/akz142857/Halro/internal/compatibility/anthropic"
	openaiwire "github.com/akz142857/Halro/internal/compatibility/openai"
	"github.com/akz142857/Halro/internal/contentscan"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/failurecapture"
	"github.com/akz142857/Halro/internal/id"
	"github.com/akz142857/Halro/internal/keylimit"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/limiter"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/redaction"
	"github.com/akz142857/Halro/internal/requestmeta"
	"github.com/akz142857/Halro/internal/routegate"
	"github.com/akz142857/Halro/internal/semantic"
	"github.com/akz142857/Halro/internal/tokenguard"
)

const (
	defaultMaximumOutputTokens = int64(1024)
	cleanupTimeout             = 10 * time.Second
	maxAccountableTokens       = int64(1_000_000_000_000)
)

var (
	errDeploymentConcurrency             = errors.New("deployment concurrency limit exceeded")
	defaultAnthropicNativeSchemaRegistry = sync.OnceValues(anthropicwire.NewNativeSchemaRegistry)
)

type Error struct {
	Code       string
	Message    string
	HTTPStatus int
	RetryAfter time.Duration
	// Param names the field of the caller's request the failure is about, in
	// the caller's own wire shape ("messages[0].content[1].image_url"). It is
	// empty whenever nothing named a field, which is most failures — a budget
	// refusal or a rate limit is about the request as a whole. A facade that
	// has somewhere to put it renders it; the Anthropic surface has no such
	// field and ignores it.
	Param string
	Cause error
}

func (e *Error) Error() string {
	return e.Message
}

func (e *Error) Unwrap() error {
	return e.Cause
}

type Service struct {
	auth                  *auth.Snapshot
	registry              *provider.Registry
	accounting            *budget.Manager
	limiter               *limiter.Manager
	redactor              *redaction.Engine
	routes                *routegate.Gate
	failureReasons        failureReasonCounters
	maxAttempts           int
	maxAttemptsPerTarget  int
	retryBaseDelay        time.Duration
	retryMaxDelay         time.Duration
	retryJitter           bool
	tokenGuard            *tokenguard.Manager
	providerConcurrency   *provider.ConcurrencyManager
	deploymentConcurrency *provider.ConcurrencyManager
	rejections            rejectionCounters
	// keyRate is the ceiling under every authenticated request Halro may
	// answer without reaching beginRequestRun. See admitKeyRate.
	keyRate       keylimit.Limiter
	sourceHashKey [32]byte
	// instanceID identifies this process. It is what tells a reservation left
	// behind by a crash apart from one another request is holding right now.
	instanceID                    string
	resourceSubmissions           sync.Map
	now                           func() time.Time
	resources                     InferenceResourcesResourceStore
	resourceObjectDir             string
	resourceObjectSealer          ResourceObjectSealer
	resourceObjectReplicator      func(context.Context, string, []byte) error
	deferred                      *deferredEngine
	deferredExecutionTimeout      time.Duration
	contentScanner                contentscan.Scanner
	pricing                       PriceSelector
	pricingClockRollbackTolerance time.Duration
	pricingClockForwardTolerance  time.Duration
	pricingUnknownPolicy          string
	logger                        *slog.Logger
	// failureCapture stores what a failed request carried. Nil disables it, and
	// nil is the default: this is the only store that holds material a caller
	// wrote, so it is something an operator turns on rather than something a
	// gateway does unless told otherwise.
	failureCapture FailureCapture
	// Capture writes run behind one bounded worker. A failed upstream must not
	// be able to turn slow storage into one blocked goroutine per socket, while
	// one worker preserves the store's ordering and daily-ceiling accounting.
	captureMu        sync.Mutex
	captureQueue     chan failurecapture.Record
	captureCancel    context.CancelFunc
	captureDone      chan struct{}
	captureCloseOnce sync.Once
	captureClosed    bool
	captureAsync     bool
	// captureDegraded reports the store's first write failure and nothing
	// after it. A disk that cannot take a capture cannot take the next one
	// either, and the operator needs to be told once.
	captureDegraded atomic.Bool
}

func (s *Service) AuthorizeGovernance(ctx context.Context, plaintextKey string, scope domain.GatewayScope) (auth.AuthResult, error) {
	principal, err := s.auth.Authenticate(plaintextKey, s.now())
	if err != nil {
		return auth.AuthResult{}, gatewayError("invalid_api_key", "invalid API key", 401, err)
	}
	if err := authorizeSource(ctx, principal.Project); err != nil {
		return auth.AuthResult{}, err
	}
	if !principal.Project.RunGovernance.Enabled {
		return auth.AuthResult{}, gatewayError("run_governance_disabled", "run governance is not enabled for this project", 403, nil)
	}
	if !domain.HasGatewayScope(principal.Key.Scopes, scope) {
		return auth.AuthResult{}, gatewayError("gateway_key_scope_denied", "gateway key does not allow this operation", 403, nil)
	}
	return principal, nil
}

type PriceSelector interface {
	SelectDeploymentPriceVersion(context.Context, string, time.Time) (domain.DeploymentPriceVersion, error)
}

type PricePinStore interface {
	PriceSelector
	LockDeploymentPricingShared(string) func()
	PrepareDeploymentPricePin(context.Context, string, string, time.Time, time.Time, time.Duration, time.Duration) (domain.DeploymentPriceVersion, domain.PriceSnapshot, domain.PricePinIntent, error)
	CommitDeploymentPricePin(context.Context, string, string, uint64, time.Time) (domain.PricePinIntent, error)
	DeletePreparedDeploymentPricePin(context.Context, string) error
}

func NewService(authSnapshot *auth.Snapshot, registry *provider.Registry, accounting *budget.Manager) (*Service, error) {
	return NewServiceWithOptions(authSnapshot, registry, accounting, ServiceOptions{})
}

type ServiceOptions struct {
	MaxAttempts int
	// RouteGate decides whether a target may be used. Required: a Service
	// without one would offer every target unconditionally, including ones an
	// upstream has plainly refused.
	RouteGate            *routegate.Gate
	MaxAttemptsPerTarget int
	RetryBaseDelay       time.Duration
	RetryMaxDelay        time.Duration
	RetryJitter          bool
	TokenGuard           *tokenguard.Manager
	Redactor             *redaction.Engine
	Resources            InferenceResourcesResourceStore
	ResourceObjectDir    string
	ResourceObjectSealer ResourceObjectSealer
	// ResourceObjectReplicator must not return until the encrypted object is
	// durably available on the HA quorum. It runs after the local atomic rename
	// and before callers may persist metadata naming the object.
	ResourceObjectReplicator func(context.Context, string, []byte) error
	// DeferredResponseWorkers bounds how many deferred submissions this
	// instance executes at once, above and beyond each Project's own
	// concurrency limit. Zero takes the default.
	DeferredResponseWorkers int
	// DeferredExecutionTimeout bounds one deferred attempt the way
	// route_total_timeout bounds a synchronous one. SafeTransport caps the
	// connect and the response header; a body arriving one byte at a time is
	// capped by nothing. Zero takes the default.
	DeferredExecutionTimeout      time.Duration
	ContentScanner                contentscan.Scanner
	Pricing                       PriceSelector
	PricingClockRollbackTolerance time.Duration
	PricingClockForwardTolerance  time.Duration
	PricingUnknownPolicy          string
	// FailureCapture stores the payload of a failed request. Nil, the default,
	// captures nothing.
	FailureCapture FailureCapture

	// Logger records provider attempts that failed. A gateway answers its caller
	// with a deliberately opaque envelope — no upstream status, code or sentence,
	// because that is the caller's side of a trust boundary — which left the
	// operator with a 502 and nothing at all to read. Nil selects a discarding
	// logger so tests and embedders need not supply one.
	Logger *slog.Logger

	// Now overrides the clock the whole service reads: authentication
	// timestamps, price selection, rate-limit buckets and Token Guard windows
	// all come from it. Without it a test in another package cannot fix the
	// gateway's idea of the time, which is how a "passes today, fails tomorrow"
	// test gets written. Nil selects time.Now.
	Now func() time.Time
}

type requestRun struct {
	unfinished                  *activeAttempt
	service                     *Service
	principal                   auth.AuthResult
	policyLease                 *limiter.Lease
	tokenGuardLease             *tokenguard.Lease
	requestLease                budget.Request
	requestID                   string
	actualTPMTokens             int64
	providerCalled              bool
	providerFailed              bool
	finalized                   bool
	tokenGuardPricingViewDigest string
	// What the terminal failure record reports, accumulated as the request
	// runs. failure is the last attempt failure seen — the one that decided the
	// outcome, since a request cannot end badly on an attempt that succeeded —
	// and lastTarget is where the last attempt ran, which is the only context a
	// render failure has to offer.
	acceptedAt    time.Time
	failure       FailureDescriptor
	lastTarget    provider.Target
	attemptCount  int
	fallbackCount int
	// What a failed request carried, held as references and serialized only if
	// the request actually fails. Nil whenever capture is switched off, so the
	// successful path pays nothing for a feature it does not use. The Gateway
	// request preserves the caller-facing field names; capturedRequest is the
	// provider-neutral form after Halro has processed it.
	capturedGatewayRequest any
	capturedRequest        any
	capturedResponse       any
	// captureOutcome is what finalize decided, carried to close() so the write
	// happens outside the lease window. Empty means nothing was finalized, and
	// close() finalizes before it reads this.
	captureOutcome string
}

// finalize closes out the request's accounting exactly once. Every exit path
// that knows why the request ended calls this; close() covers the paths that
// return before reaching one. Without the guard the two would double-append a
// RequestFinalized event for the same request.
func (run *requestRun) finalize(outcome string) error {
	if run.finalized {
		return nil
	}
	run.finalized = true
	err := run.service.finalizeRequest(run.requestLease, outcome)
	run.recordFinalization(outcome, err)
	return err
}

func (run *requestRun) recordFinalization(outcome string, err error) {
	// One record per request, on the same once-only boundary the settlement
	// uses, so a request cannot be reported as having failed twice — and a
	// request that fell back and succeeded cannot be reported as having failed
	// at all, however many attempt warnings it left behind.
	run.logFinalFailure(outcome, err == nil)
	// The payload capture is decided here and written in close(), after the
	// leases are back. Writing it here would have held the project's
	// concurrency slot and its Token Guard lease across a file write with no
	// deadline, so a stalled data directory would have turned a diagnostic into
	// a data-plane concurrency stall — and delayed the caller's answer by the
	// write on top of it.
	run.captureOutcome = outcome
}

type activeAttempt struct {
	firstDispatch *inferenceIdempotency
	service       *Service
	run           *requestRun
	accounting    budget.Attempt
	gate          *routegate.Lease
	concurrency   *targetConcurrencyLease
	startedAt     time.Time
	pricingTarget provider.Target
	// suspendedScope records that this attempt's failure took something out of
	// service. The loop reads it: a refusal the gate now remembers is one the
	// next candidate can be tried against, which is not true of a refusal
	// nothing remembers (see the walk rule at the end of the attempt loop).
	suspendedScope bool
	// projectDeadlineExceeded records that the caller's own Project
	// MaxStreamDuration timer fired, so RouteGate abandons the lease rather
	// than blaming a shared upstream deployment or provider.
	projectDeadlineExceeded bool
}

var errProjectStreamDurationExceeded = errors.New("project max_stream_duration exceeded")

// downstreamWriteError marks a failure writing SSE bytes to the caller's
// connection (write deadline timeout, EPIPE, reset) so RouteGate never counts
// slow/disconnected clients as upstream provider failures.
type downstreamWriteError struct{ err error }

func (e downstreamWriteError) Error() string { return e.err.Error() }
func (e downstreamWriteError) Unwrap() error { return e.err }

// assertPolicySnapshotsCoverProject refuses a request whose Project names a
// redaction or Token Guard policy the live snapshot does not hold.
//
// Both engines answer a lookup miss with "no policy", and for two controls
// whose whole job is to constrain traffic that is the fail-open direction: the
// project's PII rules simply do not run, and Token Guard admits unconditionally.
// The Admin guards make a miss unreachable through the supported paths — a
// policy an enabled Project references cannot be disabled or deleted — so
// arriving here means the live snapshot is behind the durable store or one of
// those guards regressed. Both are refusal cases. An empty ID is not a miss:
// it means the Project deliberately has no policy.
func (s *Service) assertPolicySnapshotsCoverProject(principal auth.AuthResult) error {
	if id := principal.Project.RedactionPolicyID; id != "" && !s.redactor.HasPolicy(id) {
		return gatewayError(
			"configuration_stale",
			"the redaction policy this project requires is not loaded; retry shortly",
			503,
			nil,
		)
	}
	if id := principal.Project.TokenGuardPolicyID; id != "" && !s.tokenGuard.HasPolicy(id) {
		return gatewayError(
			"configuration_stale",
			"the Token Guard policy this project requires is not loaded; retry shortly",
			503,
			nil,
		)
	}
	return nil
}

func (s *Service) authorizeRequest(ctx context.Context, plaintextKey, model string) (auth.AuthResult, error) {
	principal, err := s.auth.Authenticate(plaintextKey, s.now())
	if err != nil {
		return auth.AuthResult{}, gatewayError("invalid_api_key", "invalid API key", 401, err)
	}
	if !domain.HasGatewayScope(principal.Key.Scopes, domain.GatewayScopeInference) {
		return auth.AuthResult{}, gatewayError("gateway_key_scope_denied", "gateway key does not allow inference", 403, nil)
	}
	if !slices.Contains(principal.Project.AllowedModels, model) {
		return auth.AuthResult{}, gatewayError("model_not_allowed", "model is not allowed for this project", 403, nil)
	}
	if err := authorizeSource(ctx, principal.Project); err != nil {
		return auth.AuthResult{}, err
	}
	if err := s.assertPolicySnapshotsCoverProject(principal); err != nil {
		return auth.AuthResult{}, err
	}
	return principal, nil
}

func (s *Service) resolveRequest(
	ctx context.Context,
	plaintextKey, model string,
	operation provider.Operation,
	unsupportedMessage string,
) (auth.AuthResult, []provider.Target, error) {
	principal, err := s.authorizeRequest(ctx, plaintextKey, model)
	if err != nil {
		return auth.AuthResult{}, nil, err
	}
	targets := s.registry.ResolveCandidatesFor(model, operation)
	if len(targets) == 0 {
		// Order matters: candidate resolution drops probe-unhealthy targets
		// before the operation filter, so an alias whose every deployment is
		// unhealthy is empty for every operation. Reporting that as 400
		// "unsupported" blames the request for an upstream state — the caller
		// rewrites their payload, the operator audits capabilities, and neither
		// finds anything. It is the same condition an open circuit reports, so
		// it gets the same shape.
		if s.registry.SupportsOperation(model, operation, "") {
			// Why it is unavailable, where the gate knows. "Out of quota" and
			// "this key is dead" send an operator to the billing page and the
			// credential store, and a caller to very different conclusions about
			// whether waiting helps — where one sentence for all three teaches
			// them to retry through an outage nothing is going to end.
			if refusal, explained := s.routes.Explain(s.registry.ResolveAll(model), s.now()); explained {
				return auth.AuthResult{}, nil, suspendedAliasError(refusal)
			}
			return auth.AuthResult{}, nil, gatewayError("provider_unavailable", "no healthy deployment is available for this model; retry shortly", 503, nil)
		}
		if len(s.registry.ResolveAll(model)) > 0 {
			return auth.AuthResult{}, nil, gatewayError("unsupported_feature", unsupportedMessage, 400, nil)
		}
		return auth.AuthResult{}, nil, gatewayError("model_not_found", "model route was not found", 404, nil)
	}
	return principal, targets, nil
}

// admissionMode says which rate limits this run still has to pass.
//
// A synchronous request pays all of them here. A deferred request paid its RPM
// slot when it was submitted, possibly minutes ago; charging it again on the way
// out of the queue would bill one request twice against the per-minute ceiling.
type admissionMode int

const (
	admitFullRequest admissionMode = iota
	admitExecutionOnly
)

// beginRequestRun opens the accounting for a request.
//
// payload is the operation as it will go upstream, taken here rather than at
// each protocol face so no path can be added that forgets it. It is only ever
// held as a reference: nothing is serialized unless the request fails and
// capture is switched on, so a successful call pays one pointer assignment for
// a feature it does not use — and an install with capture off pays nothing at
// all, because the run drops the reference immediately.
func (s *Service) beginRequestRun(
	ctx context.Context,
	principal auth.AuthResult,
	model string,
	targets []provider.Target,
	totalTokens, inputTokens, outputTokens int64,
	payload any,
	admission admissionMode,
) (*requestRun, error) {
	workUnitID, governanceRunID, err := s.resolveRunAttribution(ctx, principal)
	if err != nil {
		return nil, err
	}
	tokenGuardLease, pricingViewDigest, err := s.admitTokenGuard(ctx, principal, targets, totalTokens, inputTokens, outputTokens)
	if err != nil {
		return nil, err
	}
	// A refusal below this point happens before the Ledger records anything.
	// A synchronous caller decides for itself whether to retry, so its
	// admission stays counted. A deferred request goes back to its queue and
	// Halro retries it, so what its admission charged is taken back — the
	// Token Guard sample and, further down, the Project TPM — otherwise each
	// return to the queue would charge the same submission again.
	releaseTokenGuard := tokenGuardLease.Release
	if admission == admitExecutionOnly {
		releaseTokenGuard = tokenGuardLease.Retract
	}
	var policyLease *limiter.Lease
	switch admission {
	case admitExecutionOnly:
		policyLease, err = s.limiter.AcquireExecutionSlot(principal.Project, totalTokens, s.now())
	default:
		policyLease, err = s.limiter.Acquire(principal.Project, totalTokens, s.now())
	}
	if err != nil {
		releaseTokenGuard()
		return nil, s.mapLimitError(err)
	}
	releasePolicy := policyLease.Release
	if admission == admitExecutionOnly {
		releasePolicy = func() {
			// Reconciling to zero refunds the TPM the slot charged; nothing
			// was sent.
			_ = policyLease.Reconcile(0, s.now())
			policyLease.Release()
		}
	}
	requestID, supplied := requestmeta.RequestID(ctx)
	if !supplied {
		requestID, err = id.New("req")
		if err != nil {
			releasePolicy()
			releaseTokenGuard()
			return nil, gatewayError("internal_error", "unable to create request ID", 500, err)
		}
	}
	var requestLease budget.Request
	if governanceRunID != "" {
		requestLease, err = s.accounting.BeginRequestAttributed(
			ctx, principal.Project.ID, principal.Key.ID, requestID, model, workUnitID, governanceRunID,
		)
	} else {
		requestLease, err = s.accounting.BeginRequestDetailed(
			ctx, principal.Project.ID, principal.Key.ID, requestID, model,
		)
	}
	if err != nil {
		releasePolicy()
		releaseTokenGuard()
		if errors.Is(err, budget.ErrRunNotFound) {
			return nil, gatewayError("run_not_found", "run was not found", 404, err)
		}
		if errors.Is(err, budget.ErrRunNotActive) {
			return nil, gatewayError("run_not_active", "run is closed or expired", 409, err)
		}
		if errors.Is(err, budget.ErrHotStateFull) {
			return nil, accountingCapacityExhausted(err)
		}
		if governanceRunID != "" {
			return nil, gatewayError("run_governance_unavailable", "run governance state is unavailable", 503, err)
		}
		return nil, gatewayError("accounting_unavailable", "accounting is unavailable", 503, err)
	}
	run := &requestRun{
		service: s, principal: principal, policyLease: policyLease, tokenGuardLease: tokenGuardLease,
		requestLease: requestLease, requestID: requestID, tokenGuardPricingViewDigest: pricingViewDigest,
		acceptedAt: s.now(),
	}
	run.captureRequest(payload)
	if inbound, ok := requestmeta.InboundRequest(ctx); ok {
		run.captureGatewayRequest(inbound)
	}
	return run, nil
}

func (s *Service) resolveRunAttribution(ctx context.Context, principal auth.AuthResult) (string, string, error) {
	runID, supplied := requestmeta.RunID(ctx)
	if !supplied {
		return "", "", nil
	}
	if !domain.ValidRunID(runID) {
		return "", "", gatewayError("invalid_run_id", "X-Halro-Run-ID is invalid", 400, nil)
	}
	if !principal.Project.RunGovernance.Enabled {
		return "", "", gatewayError("run_governance_disabled", "run governance is not enabled for this project", 403, nil)
	}
	if !domain.HasGatewayScope(principal.Key.Scopes, domain.GatewayScopeRunAttach) {
		return "", "", gatewayError("gateway_key_scope_denied", "gateway key does not allow Run attachment", 403, nil)
	}
	governedRun, err := s.accounting.ActiveRun(principal.Project.ID, runID)
	if errors.Is(err, budget.ErrRunNotFound) {
		return "", "", gatewayError("run_not_found", "run was not found", 404, err)
	}
	if errors.Is(err, budget.ErrRunNotActive) {
		return "", "", gatewayError("run_not_active", "run is closed or expired", 409, err)
	}
	if err != nil {
		return "", "", gatewayError("run_governance_unavailable", "run attribution could not be verified", 503, err)
	}
	return governedRun.WorkUnitID, governedRun.ID, nil
}

func (run *requestRun) close() {
	// If the adapter unwinds before returning, close the started attempt
	// on its frozen bounds and release concurrency. The panic still propagates.
	if a := run.unfinished; a != nil {
		failure := &provider.Error{Class: provider.ErrorUnknown, Ambiguous: true, Message: "provider attempt interrupted"}
		lease := a.accounting
		estimate := settlementForResult(semantic.GenerateResult{}, failure, lease.PreparedInputTokens, lease.PreparedOutputTokens, a.pricingTarget, lease.ReservationMicrosUSD)
		if err := a.finish(failure, estimate); err == nil {
			_ = run.finalize("provider_error")
		}
	}

	// A request that was accepted into the ledger but never finalized stays
	// "in flight" forever: the usage aggregate keeps its entry, the entry is
	// checkpointed into bbolt, and halro_active_requests never comes back
	// down. Rejections that never reach a provider — budget exhausted, breaker
	// open, concurrency full — are the paths most likely to return before any
	// caller thinks to finalize, and they are also the cheapest to trigger in
	// bulk. Finalizing here makes "the run ended" the thing that closes the
	// accounting, rather than every individual return statement remembering to.
	if !run.finalized {
		_ = run.finalize("rejected")
	}
	run.tokenGuardLease.Release()
	_ = run.policyLease.Reconcile(run.actualTPMTokens, run.service.now())
	run.policyLease.Release()
	if run.providerCalled {
		run.service.tokenGuard.Complete(
			run.principal.Project.TokenGuardPolicyID,
			run.principal.Project.ID,
			run.principal.Key.ID,
			run.service.now(),
			run.providerFailed,
		)
	}
	// Last, and only now: every lease this request held is back, and the caller
	// already has their answer, so a slow or stuck write costs this goroutine
	// and nothing else.
	run.writeCapture(run.captureOutcome)
}

func (run *requestRun) recordProviderResult(providerErr error, settlement budget.Settlement) {
	run.providerCalled = true
	run.providerFailed = providerErr != nil
	run.actualTPMTokens = accumulateTPMTokens(run.actualTPMTokens, settlement)
}

// exhaustedAttemptsError maps whatever stopped the last attempt onto a response.
//
// One of its cases never has to wait for the attempts to be exhausted: the daily
// budget belongs to the project, not to a target, so no other candidate can
// change the answer. Walking the rest of them re-runs price selection, takes the
// pricing lock, writes a pin, fails the same check and deletes the pin again —
// once per candidate, on every request, for as long as the budget stays spent.
// The callers return on budget.ErrExceeded rather than continuing.
func (s *Service) exhaustedAttemptsError(lastErr error) error {
	var fatal *Error
	switch {
	case errors.As(lastErr, &fatal):
		// startAttempt's fatal failures — token_guard_blocked, accounting
		// unavailability — arrive already mapped, with the status and code the
		// policy decision chose. Re-mapping them through mapProviderError would
		// report a policy refusal as a 502 provider outage, inviting clients to
		// retry requests that must not be retried. The multi-target loops check
		// this themselves before retrying; the single-target native paths rely
		// on this case.
		return fatal
	case errors.Is(lastErr, budget.ErrExceeded):
		s.rejections.budget.Add(1)
		return gatewayError("budget_exceeded", "daily budget exceeded", 403, lastErr)
	case errors.Is(lastErr, budget.ErrRunExceeded):
		s.rejections.runBudget.Add(1)
		return gatewayError("run_budget_exceeded", "run budget exceeded", 403, lastErr)
	case errors.Is(lastErr, errDeploymentConcurrency):
		return gatewayError("deployment_concurrency_limit_exceeded", "deployment concurrency limit exceeded", 429, lastErr)
	case errors.Is(lastErr, provider.ErrConcurrency):
		err := gatewayError("provider_concurrency_limit_exceeded", "all eligible providers are at their concurrency limit", 429, lastErr)
		err.RetryAfter = time.Second
		return err
	case errors.Is(lastErr, routegate.ErrSuspended):
		return gatewayError("provider_unavailable", "every provider for this model is suspended", 503, lastErr)
	case errors.Is(lastErr, context.Canceled), errors.Is(lastErr, context.DeadlineExceeded):
		return lastErr
	case lastErr != nil:
		return mapProviderError(lastErr)
	default:
		return gatewayError("provider_unavailable", "no provider attempt was available", 503, nil)
	}
}

// suspendedAliasError turns a gate refusal into the caller's answer.
//
// It names no upstream, credential or deployment. The caller is on the other
// side of a trust boundary, and which of an operator's accounts ran dry is not
// something a Gateway key should be able to enumerate by watching error bodies.
// Identity goes to the console and the Admin API, which are on this side.
//
// A dead credential carries no Retry-After at all. Nothing is scheduled to fix
// it, and a hint that says otherwise is an invitation to a retry loop that
// cannot succeed.
func suspendedAliasError(refusal routegate.Refusal) *Error {
	message := "every provider for this model is temporarily out of service; retry shortly"
	switch refusal.Kind {
	case routegate.RefusalQuotaExhausted:
		message = "every provider for this model has exhausted its quota"
	case routegate.RefusalCredentialUnusable:
		message = "every provider for this model has an unusable credential; an operator must act"
	}
	err := gatewayError("all_candidates_suspended", message, 503, nil)
	err.RetryAfter = refusal.RetryAfter
	return err
}

func terminalProviderError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return mapProviderError(err)
}

func (s *Service) startAttempt(
	ctx context.Context,
	run *requestRun,
	target provider.Target,
	operation provider.Operation,
	inputTokens, outputTokens int64,
	targetIndex, targetTry, attemptNumber int,
) (*activeAttempt, error) {
	resolved, ok := target.ResolveOperation(operation)
	if !ok {
		return nil, errors.New("provider operation primitive is unavailable")
	}
	gateLease, err := s.routes.Admit(target, s.now())
	if err != nil {
		return nil, err
	}
	providerLease, err := s.acquireTargetConcurrency(target)
	if err != nil {
		gateLease.Abandon()
		if errors.Is(err, errDeploymentConcurrency) {
			s.rejections.deploymentConcurrency.Add(1)
		} else {
			s.rejections.providerConcurrency.Add(1)
		}
		return nil, err
	}
	var pricingUnlock func()
	var pinStore PricePinStore
	var pinIntent *domain.PricePinIntent
	var unknownPolicyEvidence *domain.UnknownPricePolicyEvidence
	forcedAttemptID := ""
	reservation, leaseMode, snapshot, pricedTarget := int64(0), ledger.LeaseMode(""), (*domain.PriceSnapshot)(nil), target
	if candidate, ok := s.pricing.(PricePinStore); ok && target.DeploymentID != "" {
		pinStore = candidate
		pricingUnlock = pinStore.LockDeploymentPricingShared(target.DeploymentID)
		forcedAttemptID, err = id.New("att")
		if err == nil {
			// Capture one reading: two time.Now calls can straddle suspension
			// or rescheduling and manufacture a mismatched clock pair. UTC()
			// strips only the wall copy's monotonic component.
			pricingObservedAt := s.now()
			pricingSelectedAt := pricingObservedAt.UTC()
			if pricingObservedAt == pricingObservedAt.Round(0) {
				// An injected wall-only clock still needs an independent elapsed
				// witness; otherwise wall jumps subtract themselves to zero.
				pricingObservedAt = time.Now()
			}
			var price domain.DeploymentPriceVersion
			var captured domain.PriceSnapshot
			var intent domain.PricePinIntent
			price, captured, intent, err = pinStore.PrepareDeploymentPricePin(ctx, target.DeploymentID, forcedAttemptID, pricingSelectedAt, pricingObservedAt, s.pricingClockRollbackTolerance, s.pricingClockForwardTolerance)
			if err == nil && (intent.AttemptID != forcedAttemptID || intent.DeploymentID != target.DeploymentID) {
				// Never commit or delete another attempt's price pin.
				err = errors.New("price pin does not match the selected attempt and deployment")
			}
			if err == nil {
				if intent.ClockForwardGapNanos > 0 {
					s.logger.Warn("pricing clock observation gap accepted for unchanged free price", "deployment_id", target.DeploymentID, "price_version_id", intent.PriceVersionID, "clock_gap_ms", time.Duration(intent.ClockForwardGapNanos).Milliseconds())
				}
				reservation, leaseMode, snapshot, pricedTarget, err = accountingTermsFromSnapshot(price, captured, target, inputTokens, outputTokens)
				pinIntent = &intent
			} else if errors.Is(err, domain.ErrPriceUnavailable) {
				unknownPolicyEvidence, err = s.unknownPricePolicyEvidence(run.principal)
				if err == nil {
					captured = domain.NewUnknownPriceSnapshot(pricingSelectedAt)
					reservation, leaseMode, snapshot, pricedTarget = 0, ledger.LeaseModeUnknownAllowed, &captured, target
				}
			}
		}
	} else {
		reservation, leaseMode, snapshot, pricedTarget, err = s.prepareAccountingLease(ctx, target, inputTokens, outputTokens)
	}
	if err != nil {
		if pinIntent != nil {
			_ = pinStore.DeletePreparedDeploymentPricePin(context.Background(), pinIntent.AttemptID)
		}
		if pricingUnlock != nil {
			pricingUnlock()
		}
		providerLease.Release()
		gateLease.Abandon()
		finalizeErr := run.finalize("accounting_error")
		return nil, gatewayError(
			"accounting_unavailable", "accounting is unavailable", 503,
			errors.Join(err, finalizeErr),
		)
	}
	if decision := s.tokenGuard.RecheckCost(run.tokenGuardLease, reservation, s.now()); !decision.Allowed {
		if pinIntent != nil {
			_ = pinStore.DeletePreparedDeploymentPricePin(context.Background(), pinIntent.AttemptID)
		}
		if pricingUnlock != nil {
			pricingUnlock()
		}
		providerLease.Release()
		gateLease.Abandon()
		s.rejections.tokenGuard.Add(1)
		finalizeErr := run.finalize("token_guard_rejected")
		return nil, gatewayError("token_guard_blocked", "the current attempt price exceeds Token Guard cost limits", http.StatusForbidden, finalizeErr)
	}
	metadata := budget.AttemptMetadata{
		RouteID: target.ID, DeploymentID: target.DeploymentID,
		ProviderID: target.ProviderID, OfferingID: target.OfferingID, ProfileID: target.ProfileID,
		AccountRegionID: target.AccountRegionID,
		ProviderModel:   target.ProviderModel, ProviderPrimitive: resolved.ProviderPrimitive(),
		AttemptNumber: attemptNumber, RetryCount: targetTry, FallbackCount: targetIndex,
		FixedFeeExempt: target.FixedFeeExempt, ProviderResourceID: target.ProviderResourceID,
		CacheWriteRateEvidence: pricedTarget.CacheWriteRateEvidence,
	}
	var attempt budget.Attempt
	if snapshot == nil {
		metadata.PreparedInputTokens, metadata.PreparedOutputTokens = inputTokens, outputTokens
		attempt, err = s.accounting.ReserveAttemptDetailed(ctx, run.requestLease, run.principal.Project.DailyBudgetMicrosUSD, reservation, metadata)
	} else {
		attempt, err = s.accounting.ReserveLeaseDetailed(ctx, run.requestLease, run.principal.Project.DailyBudgetMicrosUSD, budget.LeaseSpec{
			AttemptID: forcedAttemptID,
			Mode:      leaseMode, ReservationMicrosUSD: reservation, PriceSnapshot: snapshot,
			PreparedInputTokens: inputTokens, PreparedOutputTokens: outputTokens,
			RecoveryKey:                 "accounting-recovery-v1",
			UnknownPolicyEvidence:       unknownPolicyEvidence,
			TokenGuardPricingViewDigest: run.tokenGuardPricingViewDigest,
		}, metadata)
	}
	if err != nil {
		if pinIntent != nil {
			_ = pinStore.DeletePreparedDeploymentPricePin(context.Background(), pinIntent.AttemptID)
		}
		if pricingUnlock != nil {
			pricingUnlock()
		}
		providerLease.Release()
		gateLease.Abandon()
		if errors.Is(err, budget.ErrExceeded) || errors.Is(err, budget.ErrRunExceeded) {
			return nil, err
		}
		if errors.Is(err, budget.ErrRunNotActive) {
			finalizeErr := run.finalize("run_not_active")
			return nil, gatewayError("run_not_active", "run is closed or expired", 409, errors.Join(err, finalizeErr))
		}
		if errors.Is(err, budget.ErrRunPriceUnavailable) {
			finalizeErr := run.finalize("price_unavailable")
			return nil, gatewayError("price_unavailable", "a priced target is required for a run budget", 409, errors.Join(err, finalizeErr))
		}
		if run.requestLease.RunID != "" {
			finalizeErr := run.finalize("run_governance_unavailable")
			return nil, gatewayError("run_governance_unavailable", "run governance state is unavailable", 503, errors.Join(err, finalizeErr))
		}
		finalizeErr := run.finalize("accounting_error")
		return nil, gatewayError(
			"accounting_unavailable", "accounting is unavailable", 503,
			errors.Join(err, finalizeErr),
		)
	}
	firstDispatch, dispatchErr := s.protectDispatch(ctx, pinStore, pinIntent, attempt.ReservationSequence)
	if pricingUnlock != nil {
		pricingUnlock()
	}
	if dispatchErr != nil {
		providerLease.Release()
		gateLease.Abandon()
		var markErr *Error
		if errors.As(dispatchErr, &markErr) {
			cleanupErr := s.settleAttempt(attempt, budget.Settlement{Outcome: "resource_store_unavailable", FailurePhase: phasePreProvider})
			finalizeErr := run.finalize("resource_store_unavailable")
			return nil, errors.Join(dispatchErr, cleanupErr, finalizeErr)
		}
		cleanupErr := s.settleAttempt(attempt, budget.Settlement{Outcome: ledger.OutcomePinCommitFailed, FailurePhase: phaseAccounting})
		finalizeErr := run.finalize("accounting_error")
		return nil, gatewayError("accounting_unavailable", "accounting price pin could not be committed", 503, errors.Join(dispatchErr, cleanupErr, finalizeErr))
	}
	if err := s.accounting.MarkStarted(ctx, attempt); err != nil {
		providerLease.Release()
		gateLease.Abandon()
		cleanupErr := s.settleAttempt(attempt, budget.Settlement{Outcome: "start_failed", FailurePhase: phaseAccounting})
		undoErr := firstDispatch.undoDispatch(cleanupErr)
		finalizeErr := run.finalize("accounting_error")
		return nil, gatewayError(
			"accounting_unavailable", "accounting is unavailable", 503,
			errors.Join(err, cleanupErr, undoErr, finalizeErr),
		)
	}
	// What the terminal failure record reports about the chain. Recorded here
	// rather than at the call sites because this is the one place every
	// protocol face opens an attempt through, and the counts have to survive a
	// path that returns without another line remembering to update them.
	run.attemptCount = attemptNumber
	if targetIndex > run.fallbackCount {
		run.fallbackCount = targetIndex
	}
	run.lastTarget = pricedTarget
	active := &activeAttempt{
		service: s, run: run, accounting: attempt, gate: gateLease, firstDispatch: firstDispatch,
		concurrency: providerLease, startedAt: s.now(), pricingTarget: pricedTarget,
	}
	if attempt.ProviderResourceID == "" {
		run.unfinished = active
	}
	return active, nil
}

func accountingTermsFromSnapshot(price domain.DeploymentPriceVersion, snapshot domain.PriceSnapshot, target provider.Target, inputTokens, outputTokens int64) (int64, ledger.LeaseMode, *domain.PriceSnapshot, provider.Target, error) {
	reservation, err := snapshotReservationCost(snapshot, target, inputTokens, outputTokens)
	if err != nil {
		return 0, "", nil, target, gatewayError("accounting_error", "unable to estimate request cost", http.StatusServiceUnavailable, err)
	}
	mode := ledger.LeaseModeMetered
	if price.BillingMode == domain.BillingModeFree {
		mode = ledger.LeaseModeFree
	}
	if mode == ledger.LeaseModeMetered && reservation == 0 {
		// A metered lease has to reserve something — the Ledger refuses one that
		// reserves nothing — and an operation with no span to price still opens
		// an attempt: count_tokens prepares zero tokens, so an ordinary metered
		// price derives zero and the endpoint could not run at all. The unpriced
		// path floors the same way; this one did not.
		reservation = 1
	}
	priced := target
	rates := snapshot.Tier()
	priced.InputMicrosPerMillion = rates.InputMicrosPerMillion
	priced.CachedInputMicrosPerMillion = rates.CachedInputMicrosPerMillion
	priced.CacheWriteMicrosPerMillion = rates.CacheWriteMicrosPerMillion
	priced.CacheWriteLongMicrosPerMillion = rates.CacheWriteLongMicrosPerMillion
	priced.CacheWriteRateEvidence = price.CacheWriteRateEvidence
	priced.OutputMicrosPerMillion = rates.OutputMicrosPerMillion
	priced.FixedRequestMicrosUSD = rates.FixedRequestMicrosUSD
	priced.PriceScheduleTier = rates.Provenance
	return reservation, mode, &snapshot, priced, nil
}

func snapshotReservationCost(snapshot domain.PriceSnapshot, target provider.Target, inputTokens, outputTokens int64) (int64, error) {
	if err := validateVideoQuote(snapshot, target); err != nil {
		return 0, err
	}
	if target.OrdinaryInputEstimate {
		cost, err := snapshot.CalculateAttempt(domain.BilledTokens{Input: inputTokens, Output: outputTokens}, target.FixedFeeExempt)
		return cost.TotalCostMicrosUSD, err
	}
	return snapshot.ReservationCost(inputTokens, outputTokens)
}

func (s *Service) prepareAccountingLease(ctx context.Context, target provider.Target, inputTokens, outputTokens int64) (int64, ledger.LeaseMode, *domain.PriceSnapshot, provider.Target, error) {
	if s.pricing == nil {
		reservation, err := estimateReservation(inputTokens, outputTokens, target)
		return reservation, "", nil, target, err
	}
	selectedAt := s.now().UTC()
	price, err := s.pricing.SelectDeploymentPriceVersion(ctx, target.DeploymentID, selectedAt)
	if err != nil {
		return 0, "", nil, target, gatewayError("price_unavailable", "an effective price is unavailable", http.StatusServiceUnavailable, err)
	}
	snapshot, err := domain.NewVersionedPriceSnapshot(price, selectedAt)
	if err != nil {
		return 0, "", nil, target, gatewayError("accounting_error", "unable to snapshot request price", http.StatusServiceUnavailable, err)
	}
	return accountingTermsFromSnapshot(price, snapshot, target, inputTokens, outputTokens)
}

func (attempt *activeAttempt) prepareSettlement(providerErr error, settlement budget.Settlement) budget.Settlement {
	attempt.run.unfinished = nil
	attempt.logProviderFailure(providerErr)
	// The upstream's own answer, kept for the capture store and nowhere else.
	// The log deliberately refuses it — a provider body is the one place a
	// refused credential is most likely to be quoted back — and the store is
	// where that material can be held under encryption, a clock and an audit.
	attempt.run.captureProviderFailure(providerErr)
	if providerErr == nil {
		// This attempt answered, so whatever an earlier one failed with is
		// history rather than the reason this request ends. Without clearing
		// it, a request that fell back, succeeded, and then could not have its
		// answer rendered reported the *first* target's status, provider code
		// and upstream request ID — sending an operator to an upstream with
		// the identifier of a call that worked.
		attempt.run.failure = FailureDescriptor{}
		attempt.run.capturedResponse = nil
	}
	if attempt.accounting.LeaseMode == ledger.LeaseModeUnknownAllowed {
		settlement.CommittedMicrosUSD = 0
	}
	attempt.concurrency.Release()
	attempt.run.recordProviderResult(providerErr, settlement)
	enrichSettlement(&settlement, providerErr, attempt.pricingTarget, attempt.startedAt, attempt.service.now())
	return settlement
}

func (attempt *activeAttempt) finish(providerErr error, settlement budget.Settlement) error {
	settlement = attempt.prepareSettlement(providerErr, settlement)
	if err := attempt.service.settleAttempt(attempt.accounting, settlement); err != nil {
		attempt.reportGate(providerErr)
		finalizeErr := attempt.run.finalize("accounting_error")
		return gatewayError(
			"accounting_unavailable", "request accounting could not be finalized", 503,
			errors.Join(err, finalizeErr),
		)
	}
	attempt.reportGate(providerErr)
	return nil
}

// Embeddings arrive here fully rendered. The final outcome is known
// without running any more provider-dependent work before settlement.
func (attempt *activeAttempt) finishEmbedding(settlement budget.Settlement) error {
	const outcome = "success"
	run := attempt.run
	if !attempt.service.accounting.CanGroupSettlement() || attempt.accounting.ProviderResourceID != "" {
		if err := attempt.finish(nil, settlement); err != nil {
			return err
		}
		if err := run.finalize(outcome); err != nil {
			return gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, err)
		}
		return nil
	}
	settlement = attempt.prepareSettlement(nil, settlement)
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	err := attempt.service.accounting.SettleAndFinalize(ctx, attempt.accounting, settlement, outcome)
	attempt.reportGate(nil)
	if err != nil {
		return gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, errors.Join(err, run.finalize("accounting_error")))
	}
	run.finalized = true
	run.recordFinalization(outcome, nil)
	return nil
}

// logProviderFailure records an attempt the upstream did not complete, and
// keeps what it learned on the run so the terminal record does not have to
// classify the same error a second time.
//
// What the caller is told and what the operator is told are different answers on
// purpose. The response carries a fixed sentence and no upstream detail, because
// the caller is on the other side of a trust boundary. The log is on this side,
// so it names the route that failed and how the failure was classified — which
// is what decides whether the attempt was retried, whether the breaker counted
// it, and whether a fallback target was tried.
//
// The upstream's own sentence is not written; describeProviderFailure holds the
// reasoning for that, and for why an unclassified error is logged by Go type
// rather than by text. One exception stays here: a refusal Halro produced itself
// — a transport policy rejection, a response it would not decode — carries no
// provider body and is the case an operator most needs, so that text is logged,
// on the same rule the connection tests use. An error with no upstream status is
// one Halro wrote.
//
// This stays at WARN. The attempt is not the request: promoting it would report
// a request that fell back and succeeded as a failure, which is the one
// distinction this whole design exists to keep.
func (attempt *activeAttempt) logProviderFailure(providerErr error) {
	if providerErr == nil {
		return
	}
	descriptor := describeProviderFailure(providerErr, attempt.pricingTarget)
	attempt.run.failure = descriptor
	// Counted from the same descriptor the log is written from, so the metric
	// and the record can never disagree about how one failure classified.
	attempt.service.failureReasons.observe(descriptor)
	attributes := append([]any{"request_id", attempt.run.requestID}, descriptor.attributes()...)
	attributes = append(attributes, "retryable", descriptor.Retryable)
	if descriptor.Ambiguous {
		attributes = append(attributes, "ambiguous", true)
	}
	var classified *provider.Error
	if errors.As(providerErr, &classified) && classified.StatusCode == 0 {
		attributes = append(attributes, "reason", providerFailureReason(classified))
	}
	attempt.service.logger.Warn("provider attempt failed", attributes...)
}

// providerFailureReason unwraps the cause a provider error carries. Error stops
// at its own headline, so a transport refusal reads as a bare "provider request
// failed" — losing the address or allowlist entry that actually refused it.
func providerFailureReason(classified *provider.Error) string {
	if classified.Cause == nil {
		return classified.Message
	}
	cause := classified.Cause.Error()
	if classified.Message == "" || strings.Contains(cause, classified.Message) {
		return cause
	}
	return classified.Message + ": " + cause
}

// abort releases everything startAttempt took, for a request that fails after
// the attempt exists but before the provider is ever called. finish is the wrong
// tool there: it judges the target, and a local failure says nothing about the
// upstream's health — so the gate claim is abandoned, which returns a probe slot
// without counting as either a success or a failure.
//
// Every caller of startAttempt needs this on its local-failure paths. Writing it
// out five times is how three of them came to be missing it.
func (attempt *activeAttempt) abort(outcome string) error {
	attempt.run.unfinished = nil
	attempt.concurrency.Release()
	attempt.gate.Abandon()
	// phasePreProvider, because that is what abort is for: the attempt exists
	// and the upstream was never called. Leaving it blank made the record
	// indistinguishable from one written before the field existed, which the
	// console reads as "this predates the field" and says so in words.
	cleanupErr := attempt.service.settleAttempt(attempt.accounting, budget.Settlement{
		Outcome: outcome, FailurePhase: phasePreProvider,
	})
	undoErr := attempt.firstDispatch.undoDispatch(cleanupErr)
	finalizeErr := attempt.run.finalize(outcome)
	return errors.Join(cleanupErr, undoErr, finalizeErr)
}

// reportGate tells the gate what this attempt learned, except when the caller
// went away. A cancelled read surfaces from the transport as a truncated
// response, indistinguishable from the provider cutting the stream, so without
// this a wave of client disconnects — a frontend deploy, a gateway restart —
// would suspend upstreams that never faltered.
//
// It records whether anything was suspended, because that is what the attempt
// loop needs: a refusal the gate now remembers is one the next candidate can be
// tried against without the request paying for that discovery again.
func (attempt *activeAttempt) reportGate(providerErr error) {
	if providerErr != nil {
		if errors.Is(providerErr, redaction.ErrPolicyRejected) {
			// The upstream produced a response; local outbound redaction
			// rejected it. Do not suspend the healthy upstream.
			attempt.gate.Done(nil, attempt.service.now())
			return
		}
		var writeErr downstreamWriteError
		if errors.Is(providerErr, context.Canceled) ||
			errors.As(providerErr, &writeErr) ||
			attempt.projectDeadlineExceeded ||
			errors.Is(providerErr, errProjectStreamDurationExceeded) {
			attempt.gate.Abandon()
			return
		}
	}
	if providerErr == nil {
		attempt.gate.Done(nil, attempt.service.now())
		return
	}
	observation := observationFor(attempt.run.failure, providerErr)
	attempt.suspendedScope = attempt.gate.Done(&observation, attempt.service.now())
}

// observationFor is the one place a classified failure becomes something the
// gate can act on. It is built from the descriptor the attempt log was written
// from, so the two cannot disagree about what happened, and it carries only
// identifiers and enumerations — an upstream's own sentence never reaches the
// gate.
func observationFor(descriptor FailureDescriptor, providerErr error) routegate.Observation {
	observation := routegate.Observation{
		Reason:    descriptor.ProviderFailureReason,
		Class:     descriptor.Class,
		Status:    descriptor.ProviderStatus,
		Code:      descriptor.ProviderCode,
		Malformed: descriptor.Class == provider.ErrorMalformed,
	}
	var classified *provider.Error
	if errors.As(providerErr, &classified) {
		observation.RetryAfter = classified.RetryAfter
	}
	return observation
}

type RejectionMetrics struct {
	// RouteCapability counts requests refused because no target behind the
	// public model could serve what was asked. It is a policy outcome like the
	// others here, not an internal fault: the route is configured, the key is
	// good, and the request names something the deployments behind it do not
	// declare.
	//
	// It is counted rather than recorded per request on purpose. The refusal
	// happens before the first ledger write, so there is no usage record to
	// carry it, and creating one would mean writing a request that never
	// started — changing what the ledger means by "request" and opening a cheap
	// write path for anything holding a valid key.
	RouteCapability uint64
	// KeyRate counts requests refused by the built-in per-Key ceiling — the
	// bound on what one authenticated caller may ask Halro to answer from its
	// own state. A rising count with no matching RPM rejections means a caller
	// is polling something that costs no provider call, which the Project
	// limiter never sees.
	KeyRate               uint64
	RPM                   uint64
	TPM                   uint64
	ProjectConcurrency    uint64
	ProviderConcurrency   uint64
	DeploymentConcurrency uint64
	Budget                uint64
	RunBudget             uint64
	TokenGuard            uint64
}

type rejectionCounters struct {
	routeCapability       atomic.Uint64
	keyRate               atomic.Uint64
	rpm                   atomic.Uint64
	tpm                   atomic.Uint64
	projectConcurrency    atomic.Uint64
	providerConcurrency   atomic.Uint64
	deploymentConcurrency atomic.Uint64
	budget                atomic.Uint64
	runBudget             atomic.Uint64
	tokenGuard            atomic.Uint64
}

func NewServiceWithOptions(
	authSnapshot *auth.Snapshot,
	registry *provider.Registry,
	accounting *budget.Manager,
	options ServiceOptions,
) (*Service, error) {
	if authSnapshot == nil || registry == nil || accounting == nil {
		return nil, errors.New("auth snapshot, provider registry, and accounting manager are required")
	}
	// These two are the library's fallback for a caller that supplies neither.
	// Production always supplies both, from gateway.max_total_attempts and
	// retry.max_attempts_per_target, and internal/config is where the numbers
	// are chosen and explained; they are mirrored here so a Service built
	// without options behaves the way a configured one does.
	if options.MaxAttempts <= 0 {
		options.MaxAttempts = 4
	}
	if options.MaxAttemptsPerTarget <= 0 {
		options.MaxAttemptsPerTarget = 1
	}
	if options.RetryBaseDelay <= 0 {
		options.RetryBaseDelay = 100 * time.Millisecond
	}
	if options.RetryMaxDelay < options.RetryBaseDelay {
		options.RetryMaxDelay = 2 * time.Second
	}
	if options.PricingClockRollbackTolerance <= 0 {
		options.PricingClockRollbackTolerance = 2 * time.Second
	}
	if options.PricingClockForwardTolerance <= 0 {
		options.PricingClockForwardTolerance = 30 * time.Second
	}
	if options.PricingUnknownPolicy == "" {
		options.PricingUnknownPolicy = "reject"
	}
	if options.PricingUnknownPolicy != "reject" && options.PricingUnknownPolicy != "allow_without_cost_governance" {
		return nil, errors.New("pricing unknown policy must be reject or allow_without_cost_governance")
	}
	var err error
	if options.RouteGate == nil {
		// A default rather than a refusal: a Service built without one is a test
		// or an embedder, and an empty gate admits everything, which is what
		// they meant. Production always supplies the shared one.
		options.RouteGate = routegate.New(routegate.Config{})
	}
	if options.TokenGuard == nil {
		options.TokenGuard, err = tokenguard.New(nil)
		if err != nil {
			return nil, err
		}
	}
	if options.Redactor == nil {
		options.Redactor = redaction.NewDefault()
	}
	if options.ContentScanner == nil {
		options.ContentScanner = contentscan.Builtin{}
	}
	if options.ResourceObjectDir != "" {
		// An object directory without a sealer would write caller-written
		// prompts and model output in the clear. There is no degraded mode
		// worth having here: refuse to build rather than start an instance
		// whose object directory is quietly a plaintext copy of its traffic.
		if options.ResourceObjectSealer == nil {
			return nil, errors.New("resource object directory requires a sealer")
		}
		options.ResourceObjectDir = filepath.Clean(options.ResourceObjectDir)
		if !filepath.IsAbs(options.ResourceObjectDir) {
			return nil, errors.New("resource object directory must be absolute")
		}
		if err := os.MkdirAll(options.ResourceObjectDir, 0o700); err != nil {
			return nil, fmt.Errorf("create resource object directory: %w", err)
		}
		if err := os.Chmod(options.ResourceObjectDir, 0o700); err != nil {
			return nil, fmt.Errorf("secure resource object directory: %w", err)
		}
	}
	var sourceHashKey [32]byte
	if _, err := cryptorand.Read(sourceHashKey[:]); err != nil {
		return nil, errors.New("generate source hashing key")
	}
	instanceID, err := id.New("inst")
	if err != nil {
		return nil, errors.New("generate service instance ID")
	}
	clock := options.Now
	if clock == nil {
		clock = time.Now
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	service := &Service{
		logger:                        logger,
		failureCapture:                options.FailureCapture,
		captureAsync:                  options.FailureCapture != nil,
		auth:                          authSnapshot,
		registry:                      registry,
		accounting:                    accounting,
		limiter:                       limiter.New(),
		redactor:                      options.Redactor,
		routes:                        options.RouteGate,
		maxAttempts:                   options.MaxAttempts,
		maxAttemptsPerTarget:          options.MaxAttemptsPerTarget,
		retryBaseDelay:                options.RetryBaseDelay,
		retryMaxDelay:                 options.RetryMaxDelay,
		retryJitter:                   options.RetryJitter,
		tokenGuard:                    options.TokenGuard,
		providerConcurrency:           provider.NewConcurrencyManager(),
		deploymentConcurrency:         provider.NewConcurrencyManager(),
		sourceHashKey:                 sourceHashKey,
		instanceID:                    instanceID,
		now:                           clock,
		resources:                     options.Resources,
		resourceObjectDir:             options.ResourceObjectDir,
		resourceObjectSealer:          options.ResourceObjectSealer,
		resourceObjectReplicator:      options.ResourceObjectReplicator,
		contentScanner:                options.ContentScanner,
		pricing:                       options.Pricing,
		pricingClockRollbackTolerance: options.PricingClockRollbackTolerance,
		pricingClockForwardTolerance:  options.PricingClockForwardTolerance,
		pricingUnknownPolicy:          options.PricingUnknownPolicy,
	}
	if options.DeferredExecutionTimeout <= 0 {
		options.DeferredExecutionTimeout = defaultDeferredExecutionTimeout
	}
	service.deferredExecutionTimeout = options.DeferredExecutionTimeout
	if service.resources != nil && service.resourceObjectDir != "" {
		service.deferred = newDeferredEngine(service, options.DeferredResponseWorkers)
	}
	return service, nil
}

func (s *Service) RejectionMetrics() RejectionMetrics {
	return RejectionMetrics{
		RouteCapability: s.rejections.routeCapability.Load(),
		KeyRate:         s.rejections.keyRate.Load(),
		RPM:             s.rejections.rpm.Load(), TPM: s.rejections.tpm.Load(),
		ProjectConcurrency:    s.rejections.projectConcurrency.Load(),
		ProviderConcurrency:   s.rejections.providerConcurrency.Load(),
		DeploymentConcurrency: s.rejections.deploymentConcurrency.Load(),
		Budget:                s.rejections.budget.Load(), RunBudget: s.rejections.runBudget.Load(), TokenGuard: s.rejections.tokenGuard.Load(),
	}
}

func (s *Service) ActiveProviderRequests() map[string]int64 {
	return s.providerConcurrency.Active()
}

func (s *Service) ActiveDeploymentRequests() map[string]int64 {
	return s.deploymentConcurrency.Active()
}

func providerConcurrencyKey(target provider.Target) string {
	if target.ProviderID != "" {
		return target.ProviderID
	}
	return target.ID
}

type targetConcurrencyLease struct {
	provider   *provider.ConcurrencyLease
	deployment *provider.ConcurrencyLease
}

func (lease *targetConcurrencyLease) Release() {
	if lease == nil {
		return
	}
	lease.deployment.Release()
	lease.provider.Release()
}

func (s *Service) acquireTargetConcurrency(target provider.Target) (*targetConcurrencyLease, error) {
	providerLease, err := s.providerConcurrency.Acquire(providerConcurrencyKey(target), target.MaxConcurrency)
	if err != nil {
		return nil, err
	}
	lease := &targetConcurrencyLease{provider: providerLease}
	lease.deployment, err = s.deploymentConcurrency.Acquire(target.DeploymentID, target.DeploymentConcurrency)
	if err != nil {
		providerLease.Release()
		return nil, fmt.Errorf("%w: %v", errDeploymentConcurrency, err)
	}
	return lease, nil
}

func (s *Service) Chat(
	ctx context.Context,
	plaintextKey string,
	request openaiapi.ChatCompletionRequest,
) (openaiapi.ChatCompletionResponse, error) {
	var response openaiapi.ChatCompletionResponse
	if err := s.chatWithRender(ctx, plaintextKey, request, func(result semantic.GenerateResult) error {
		rendered, renderErr := openaiwire.RenderGenerateResult(result)
		if renderErr != nil {
			return renderErr
		}
		response = rendered
		return nil
	}); err != nil {
		return openaiapi.ChatCompletionResponse{}, err
	}
	return response, nil
}

// chatWithRender is Chat with the wire rendering left to the caller. Messages
// reaches chat completions through here rather than through Chat itself, because
// its own two renderings have to happen inside the request rather than after it
// has been answered — for the same reason Chat's does.
//
// It is not a way around Chat's routing or its capability filtering: the request
// is decoded and routed exactly as Chat decodes and routes it, which is what
// keeps a portable Messages request confined to what the Chat wire can say.
// The optional source retains the facade identity so routing also knows which
// output renderer must carry the eventual answer, including opaque reasoning.
func (s *Service) chatWithRender(
	ctx context.Context,
	plaintextKey string,
	request openaiapi.ChatCompletionRequest,
	render func(semantic.GenerateResult) error,
	source ...semantic.Source,
) error {
	if request.Stream {
		return gatewayError("unsupported_feature", "streaming is not available yet", 400, nil)
	}
	canonical, err := openaiwire.DecodeGenerate(request)
	if err != nil {
		return gatewayError("invalid_request_error", "request cannot be represented safely", 400, err)
	}
	if len(source) > 0 {
		canonical.Source = source[0]
	}
	_, err = s.generate(ctx, plaintextKey, request.Model, canonical, render)
	return err
}

// generate is the unary generation hot path, and it is the whole of it: every
// facade decodes its own wire form into a semantic request and hands it here.
//
// It used to be Chat's body, with the other facades reaching it by rendering
// themselves into a Chat Completions request first. That worked, and it fixed
// what a request could contain to what the Chat wire can say: a Responses
// request carrying something with no Chat member — a tool the upstream runs
// itself is the case in hand — lost it at the facade, before routing could
// even see it. Nothing was silently dropped while the semantic model stayed
// inside what Chat expresses, which is exactly the constraint being removed.
//
// The steps and their order are unchanged. Resolution and capability filtering
// come first, then redaction, then the estimate the reservation is made
// against, and only then any provider work.
// render turns the semantic answer into the caller's wire form. It is passed in
// rather than applied by the facade afterwards because a render that fails is a
// request that failed, and the ledger has to hear about it before it is closed.
func (s *Service) generate(
	ctx context.Context,
	plaintextKey string,
	publicModel string,
	canonical semantic.GenerateRequest,
	render func(semantic.GenerateResult) error,
) (semantic.GenerateResult, error) {
	principal, err := s.authorizeRequest(ctx, plaintextKey, publicModel)
	if err != nil {
		return semantic.GenerateResult{}, err
	}
	targets, exists := s.registry.ResolveConfiguredCandidatesFor(publicModel, provider.OperationChat)
	if !exists {
		return semantic.GenerateResult{}, gatewayError("model_not_found", "model route was not found", 404, nil)
	}
	if len(targets) == 0 {
		return semantic.GenerateResult{}, gatewayError("unsupported_feature", "model route does not support chat completions", 400, nil)
	}
	return s.executeGenerate(ctx, principal, targets, publicModel, canonical, render, admitFullRequest, nil)
}

// executeGenerate runs a resolved request: capability filtering, redaction,
// admission, the attempt ladder, and settlement.
//
// It is separate from route resolution because the deferred tier resolves at
// submission and executes minutes later. Re-resolving at execution would serve
// an answer from a route the caller never asked for, and re-authenticating is
// impossible without holding their key — so the caller of this function decides
// how the principal and the targets were arrived at, and everything from here
// down is identical for both paths. That identity is the point: a deferred
// request's ledger events are the synchronous path's events, in the same order,
// because they are produced by the same code.
func (s *Service) executeGenerate(
	ctx context.Context,
	principal auth.AuthResult,
	targets []provider.Target,
	publicModel string,
	canonical semantic.GenerateRequest,
	render func(semantic.GenerateResult) error,
	admission admissionMode,
	requestIDOut *string,
) (_ semantic.GenerateResult, resultErr error) {
	idempotencyAdmitted := false
	candidates := targets
	fingerprintRequest := canonical
	if admission == admitFullRequest {
		// The key is reserved only once the route gate has had its say, but a
		// repeat must still be answered as one: a completed key retried while
		// its route is suspended, or its request is filtered out, is 409 and
		// not a 429 inviting a backoff loop on a key that will never run again.
		// The streaming path admits first and gives the same answer.
		defer func() {
			if resultErr != nil && !idempotencyAdmitted {
				if repeat := s.inferenceRepeatRefusal(ctx, principal, publicModel, fingerprintRequest); repeat != nil {
					resultErr = repeat
				}
			}
		}()
	}
	outputTokens, err := resolveOutputLimit(&canonical, principal.Project.MaxOutputTokens)
	if err != nil {
		return semantic.GenerateResult{}, err
	}
	targets = filterSemanticCapabilities(targets, canonical.Requirements)
	targets = filterGenerateProfileCompatibility(targets, canonical)
	targets = filterUnrenderableReasoning(targets, canonical)
	targets = filterPrimitiveTargets(targets, provider.OperationChat)
	if len(targets) == 0 {
		return semantic.GenerateResult{}, s.unservableError(
			"model route does not support the requested chat capabilities",
			unservableReasons(candidates, canonical, provider.OperationChat),
		)
	}
	canonical, err = s.redactor.ProcessInboundGenerate(principal.Project.RedactionPolicyID, canonical)
	if err != nil {
		return semantic.GenerateResult{}, gatewayError("sensitive_data_detected", "request contains secret material", 400, err)
	}
	if err := redactionPreservedRequirements(canonical); err != nil {
		return semantic.GenerateResult{}, gatewayError("sensitive_data_detected", "redacted request no longer matches the route it was filtered against", 400, err)
	}
	inputTokens := estimateGenerateInputTokens(canonical.EstimatedInputBytes(), canonical)
	if principal.Project.MaxInputTokens > 0 && inputTokens > principal.Project.MaxInputTokens {
		return semantic.GenerateResult{}, gatewayError("token_limit_exceeded", "estimated input tokens exceed the project limit", 400, nil)
	}
	totalTokens, err := addTokens(inputTokens, outputTokens)
	if err != nil {
		return semantic.GenerateResult{}, gatewayError("token_limit_exceeded", "requested token count is too large", 400, err)
	}
	targets = filterTokenCapabilities(targets, inputTokens, outputTokens/candidateCount(canonical))
	if len(targets) == 0 {
		return semantic.GenerateResult{}, gatewayError("token_limit_exceeded", "request exceeds the model deployment token limits", 400, nil)
	}
	configuredCount := len(targets)
	var failures generationFailures
	var claim *inferenceIdempotency
	if admission == admitFullRequest {
		now := s.now()
		var blocked map[string]routegate.Refusal
		targets, blocked = s.routes.FilterWithRefusals(targets, now)
		for targetID, refusal := range blocked {
			failures.record(targetID, refusal, now)
		}
		if len(targets) == 0 {
			return semantic.GenerateResult{}, failures.suspendedError(configuredCount, now)
		}
		targets = s.registry.OrderEligibleCandidates(publicModel, targets)
		idempotencyAdmitted = true
		ctx, claim, err = s.admitInferenceIdempotency(ctx, principal, targets, publicModel, fingerprintRequest)
		if err != nil {
			return semantic.GenerateResult{}, err
		}
		defer claim.settleInto(context.WithoutCancel(ctx), &resultErr)
	}
	run, err := s.beginRequestRun(ctx, principal, publicModel, targets, totalTokens, inputTokens, outputTokens, canonical, admission)
	if err != nil {
		return semantic.GenerateResult{}, err
	}
	defer run.close()
	requestID := run.requestID
	// Handed back before the first attempt, not after the last: a caller that
	// records which request paid for its work needs the identifier even when
	// the work then fails.
	if requestIDOut != nil {
		*requestIDOut = requestID
	}
	var lastErr, lastOtherErr error
	attemptCount := 0
	allDispatchesRateLimited := true
	for targetIndex, target := range targets {
		for targetTry := 0; targetTry < s.maxAttemptsPerTarget && attemptCount < s.maxAttempts; targetTry++ {
			if ctx.Err() != nil {
				lastErr = ctx.Err()
				break
			}
			if attemptCount > 0 {
				var previous error
				if targetTry > 0 {
					var upstream *provider.Error
					_, rateLimited := definitiveRateLimit(lastErr, target)
					if rateLimited || (errors.As(lastErr, &upstream) && upstream.RetryAfter > s.retryMaxDelay) {
						break
					}
					previous = lastErr
				}
				if err := s.waitRetry(ctx, attemptCount-1, previous); err != nil {
					lastErr = err
					break
				}
			}
			attempt, err := s.startAttempt(
				ctx, run, target, provider.OperationChat, inputTokens, outputTokens,
				targetIndex, targetTry, attemptCount+1,
			)
			if err != nil {
				var fatal *Error
				if errors.As(err, &fatal) {
					return semantic.GenerateResult{}, fatal
				}
				if errors.Is(err, budget.ErrExceeded) || errors.Is(err, budget.ErrRunExceeded) {
					return semantic.GenerateResult{}, s.exhaustedAttemptsError(err)
				}
				lastErr = err
				var suspended *routegate.SuspendedError
				if errors.As(err, &suspended) {
					// The refusal Admit read under its own lock. Asking the gate
					// again could find the scope already cleared and leave this
					// target out of the count that decides the answer.
					failures.record(target.ID, suspended.Refusal, s.now())
				} else {
					lastOtherErr = err
				}
				break
			}
			attemptCount++
			generation, resolveErr := target.Generation(provider.OperationChat)
			if resolveErr != nil {
				abortErr := attempt.abort("unsupported_feature")
				return semantic.GenerateResult{}, gatewayError("unsupported_feature", "generation primitive is unavailable", 400, errors.Join(resolveErr, abortErr))
			}
			semanticResponse, providerErr := generation.Generate(ctx, provider.GenerateCall{RequestID: requestID, ProviderModel: target.ProviderModel, CanonicalModelRef: target.CanonicalModelRef, Request: canonical})
			settlement := settlementForResult(
				semanticResponse, providerErr, inputTokens, outputTokens, attempt.pricingTarget, attempt.accounting.ReservationMicrosUSD,
			)
			// Rendering may panic, stall, or be interrupted by process death.
			// Persist the actual upstream charge before touching its output.
			if err := attempt.finish(providerErr, settlement); err != nil {
				return semantic.GenerateResult{}, err
			}
			if providerErr == nil {
				var failure error
				semanticResponse, err = s.redactor.ProcessOutboundGenerateResult(
					principal.Project.RedactionPolicyID, semanticResponse,
				)
				// The caller is answered with the model they named. The
				// upstream identifier never leaves this function: a public alias
				// is the whole point of the route, and restoring it per facade
				// would be one place per endpoint to forget.
				semanticResponse.Model = publicModel
				// Everything that can still refuse this answer runs before the
				// ledger is told how the request ended. Redaction can rewrite an
				// answer into one that no longer satisfies its own invariants — a
				// replacement template that expands to nothing empties a citation
				// URL — and a wire form can be unable to carry a content kind the
				// upstream produced. Both used to be discovered by the facade,
				// after finish and finalize had already committed the attempt, so
				// the ledger recorded success for a request the caller saw fail.
				// Neither a refund nor a retry is owed: the upstream call really
				// happened and really cost money. What is owed is that the record
				// and the answer say the same thing.
				outcome := "success"
				switch {
				case err != nil:
					outcome = "policy_rejected"
					failure = gatewayError(
						"sensitive_output_detected", "provider output violated redaction policy", 422, err,
					)
				default:
					if invalidErr := semanticResponse.Validate(); invalidErr != nil {
						// The policy did not reject this answer, it broke it.
						// Saying so names the operator's rule as the thing to
						// fix, where a provider error would send them upstream.
						outcome = "policy_rejected"
						failure = gatewayError(
							"redaction_policy_error",
							"redaction rewrote the provider output into one that cannot be represented",
							500, invalidErr,
						)
					} else if renderErr := render(semanticResponse); renderErr != nil {
						outcome = "provider_error"
						// The upstream succeeded, but its prose is still
						// untrusted. Capture only the safe response shape that
						// explains why the wire renderer disagreed.
						run.captureResponse(semanticResponse)
						failure = gatewayError(
							"provider_error", "provider response cannot be rendered safely", 502, renderErr,
						)
					}
				}
				if err := run.finalize(outcome); err != nil {
					return semantic.GenerateResult{}, gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, err)
				}
				if failure != nil {
					return semantic.GenerateResult{}, failure
				}
				return semanticResponse, nil
			}
			lastErr = providerErr
			upstream, rateLimited := definitiveRateLimit(providerErr, target)
			allDispatchesRateLimited = allDispatchesRateLimited && rateLimited
			if rateLimited {
				now := s.now()
				refusal := routegate.Refusal{Kind: routegate.RefusalRateLimited, RetryAfter: min(upstream.RetryAfter, routegate.MaxUpstreamRetryAfter)}
				if blocked, ok := s.routes.Blocked(target, now); ok && (upstream.RetryAfter > 0 || blocked.Kind != routegate.RefusalRateLimited) {
					refusal = blocked
				}
				failures.record(target.ID, refusal, now)
			} else {
				lastOtherErr = providerErr
				failures.record(target.ID, routegate.Refusal{}, time.Time{})
			}
			if !walkOn(providerErr, attempt) {
				if err := run.finalize("provider_error"); err != nil {
					return semantic.GenerateResult{}, gatewayError(
						"accounting_unavailable", "request accounting could not be finalized", 503, err,
					)
				}
				return semantic.GenerateResult{}, terminalProviderError(providerErr)
			}
		}
		if attemptCount >= s.maxAttempts || ctx.Err() != nil {
			break
		}
	}
	if err := run.finalize("provider_error"); err != nil {
		return semantic.GenerateResult{}, gatewayError(
			"accounting_unavailable", "request accounting could not be finalized", 503, err,
		)
	}
	if ctx.Err() != nil {
		return semantic.GenerateResult{}, ctx.Err()
	}
	if retryAfter, allRateLimited := failures.allRateLimited(configuredCount, s.now()); allRateLimited {
		if claim != nil && attemptCount > 0 && allDispatchesRateLimited {
			claim.retryableRefused = true
		}
		return semantic.GenerateResult{}, upstreamRateLimitError(retryAfter)
	}
	// A tail 429 or a newly suspended target cannot hide a failure we already
	// observed on another candidate.
	var upstream *provider.Error
	if errors.Is(lastErr, routegate.ErrSuspended) || (errors.As(lastErr, &upstream) && upstream.Class == provider.ErrorRateLimit) {
		if lastOtherErr != nil {
			return semantic.GenerateResult{}, s.exhaustedAttemptsError(lastOtherErr)
		}
		if refusal, ok := failures.otherSuspension(s.now()); ok {
			return semantic.GenerateResult{}, suspendedAliasError(refusal)
		}
	}
	failure := s.exhaustedAttemptsError(lastErr)
	var mapped *Error
	if claim != nil && attemptCount > 0 && allDispatchesRateLimited &&
		errors.As(failure, &mapped) && mapped.Code == "provider_rate_limit" {
		claim.retryableRefused = true
	}
	return semantic.GenerateResult{}, failure
}

// Responses implements the stateless Responses facade. It decodes its own wire
// form and enters the semantic generation hot path directly.
//
// It used to render itself into a Chat Completions request and call Chat, which
// decoded that back into the same semantic request one line later. Two of the
// three translations were round trip, and the shape of the middle one decided
// what a Responses request was allowed to contain.
func (s *Service) Responses(
	ctx context.Context,
	plaintextKey string,
	request openaiapi.ResponseRequest,
) (openaiapi.Response, error) {
	if request.Stream {
		return openaiapi.Response{}, gatewayError("invalid_request_error", "stream must be false", 400, nil)
	}
	// The facade routes a background submission to the deferred tier before it
	// gets here. This is the belt: a caller who reached the synchronous path
	// with background set would otherwise be answered on this connection, which
	// is the one thing they asked not to happen.
	if request.Background {
		return openaiapi.Response{}, gatewayError("invalid_request_error", "background must be false", 400, nil)
	}
	canonical, err := openaiwire.DecodeResponseGenerate(request)
	if err != nil {
		return openaiapi.Response{}, gatewayError("invalid_request_error", "request cannot be represented safely", 400, err)
	}
	var response openaiapi.Response
	if _, err := s.generate(ctx, plaintextKey, request.Model, canonical, func(result semantic.GenerateResult) error {
		rendered, renderErr := openaiwire.RenderResponseResult(result, request)
		if renderErr != nil {
			return renderErr
		}
		response = rendered
		return nil
	}); err != nil {
		return openaiapi.Response{}, err
	}
	return response, nil
}

func (s *Service) ResponsesStream(
	ctx context.Context,
	plaintextKey string,
	request openaiapi.ResponseRequest,
	emit func(openaiapi.ResponseStreamEvent) error,
) error {
	if !request.Stream {
		return gatewayError("invalid_request_error", "stream must be true", 400, nil)
	}
	canonical, err := openaiwire.DecodeResponseGenerate(request)
	if err != nil {
		return gatewayError("invalid_request_error", "request cannot be represented safely", 400, err)
	}
	renderer := openaiwire.NewResponseStreamRenderer(request)
	emittedResponseEvent := false
	streamTranslationError := func(err error) error {
		if err == nil || !emittedResponseEvent {
			return err
		}
		return &provider.Error{Class: provider.ErrorMalformed, Ambiguous: true, Message: "Responses stream failed after payload", Cause: err}
	}
	err = s.generateStream(ctx, plaintextKey, request.Model, canonical, func(chunk openaiapi.ChatCompletionResponse) error {
		event, decodeErr := openaiwire.DecodeEvent(chunk)
		if decodeErr != nil {
			return streamTranslationError(decodeErr)
		}
		events, renderErr := renderer.Accept(event)
		if renderErr != nil {
			return streamTranslationError(renderErr)
		}
		for _, responseEvent := range events {
			if emitErr := emit(responseEvent); emitErr != nil {
				return streamTranslationError(emitErr)
			}
			emittedResponseEvent = true
		}
		return nil
	}, func() error {
		events, completeErr := renderer.Complete()
		if completeErr != nil {
			return s.returnFailure(ctx, "responses", "provider stream cannot be completed safely", completeErr)
		}
		for _, event := range events {
			if emitErr := emit(event); emitErr != nil {
				return emitErr
			}
		}
		return nil
	})
	return err
}

// Messages implements the portable tier of the Anthropic Messages facade.
// Native mode has a separate, profile-pinned hot path so it cannot
// accidentally inherit portable fallback behavior.
func (s *Service) Messages(
	ctx context.Context,
	plaintextKey string,
	request anthropicapi.MessageRequest,
) (anthropicapi.Message, error) {
	if request.Stream {
		return anthropicapi.Message{}, gatewayError("invalid_request_error", "stream must be false", 400, nil)
	}
	canonical, err := anthropicwire.DecodePortable(request)
	if err != nil {
		return anthropicapi.Message{}, gatewayError("invalid_request_error", "request is not portable; use native mode with an Anthropic route", 400, err)
	}
	chatRequest, err := openaiwire.RenderGenerateRequest(canonical, request.Model)
	if err != nil {
		return anthropicapi.Message{}, gatewayError("invalid_request_error", "request cannot be translated safely", 400, err)
	}
	// Both renderings happen inside the request, not after it. They can fail —
	// reasoning content and a tool call whose arguments are not valid JSON both
	// reach here — and a failure discovered afterwards arrives too late to be
	// recorded: the attempt is settled and the request is finalized as a success
	// the caller never saw.
	var message anthropicapi.Message
	if err := s.chatWithRender(ctx, plaintextKey, chatRequest, func(semanticResult semantic.GenerateResult) error {
		chatResponse, renderErr := openaiwire.RenderGenerateResult(semanticResult)
		if renderErr != nil {
			return renderErr
		}
		result, decodeErr := openaiwire.DecodeGenerateResult(chatResponse)
		if decodeErr != nil {
			return decodeErr
		}
		rendered, renderErr := anthropicwire.RenderResult(result, request.Model)
		if renderErr != nil {
			return renderErr
		}
		message = rendered
		return nil
	}, canonical.Source); err != nil {
		return anthropicapi.Message{}, err
	}
	return message, nil
}

func (s *Service) MessagesStream(
	ctx context.Context,
	plaintextKey string,
	request anthropicapi.MessageRequest,
	emit func(anthropicapi.StreamEvent) error,
) error {
	if !request.Stream {
		return gatewayError("invalid_request_error", "stream must be true", 400, nil)
	}
	canonical, err := anthropicwire.DecodePortable(request)
	if err != nil {
		return gatewayError("invalid_request_error", "request is not portable; use native mode with an Anthropic route", 400, err)
	}
	chatRequest, err := openaiwire.RenderGenerateRequest(canonical, request.Model)
	if err != nil {
		return gatewayError("invalid_request_error", "request cannot be translated safely", 400, err)
	}
	renderer := anthropicwire.NewStreamRenderer(request.Model)
	emitted := false
	err = s.chatStream(ctx, plaintextKey, chatRequest, func(chunk openaiapi.ChatCompletionResponse) error {
		event, decodeErr := openaiwire.DecodeEvent(chunk)
		if decodeErr != nil {
			return decodeErr
		}
		events, renderErr := renderer.Accept(event)
		if renderErr != nil {
			return renderErr
		}
		for _, event := range events {
			if emitErr := emit(event); emitErr != nil {
				return emitErr
			}
			emitted = true
		}
		return nil
	}, func() error {
		events, completeErr := renderer.Complete()
		if completeErr != nil {
			return s.returnFailure(ctx, "messages", "provider stream cannot be completed safely", completeErr)
		}
		for _, event := range events {
			if emitErr := emit(event); emitErr != nil {
				return emitErr
			}
		}
		return nil
	}, canonical.Source)
	if err != nil {
		if emitted {
			return &provider.Error{Class: provider.ErrorMalformed, Ambiguous: true, Message: "Anthropic stream failed after payload", Cause: err}
		}
		return err
	}
	return nil
}

func (s *Service) MessagesNative(ctx context.Context, plaintextKey, version string, betas []string, request anthropicapi.MessageRequest) (_ anthropicapi.Message, resultErr error) {
	if request.Stream {
		return anthropicapi.Message{}, gatewayError("invalid_request_error", "stream must be false", 400, nil)
	}
	principal, target, envelope, inputTokens, outputTokens, err := s.prepareNativeMessages(ctx, plaintextKey, version, betas, request, provider.OperationMessages, true)
	if err != nil {
		return anthropicapi.Message{}, err
	}
	// Inspect the bytes the envelope will hand the provider, not the decoded
	// struct: the struct is a lossy view of them.
	payload, err := envelope.PayloadFor(target.ProfileID, 1, compatibility.NativeRequest)
	if err != nil {
		return anthropicapi.Message{}, gatewayError("internal_error", "native request payload is unavailable", 500, err)
	}
	if err := s.checkNativeInboundRedaction(principal, payload); err != nil {
		return anthropicapi.Message{}, err
	}
	totalTokens, err := addTokens(inputTokens, outputTokens)
	if err != nil {
		return anthropicapi.Message{}, gatewayError("token_limit_exceeded", "requested token count is too large", 400, err)
	}
	ctx, claim, err := s.admitInferenceIdempotency(ctx, principal, []provider.Target{target}, request.Model, struct {
		Version string          `json:"version"`
		Betas   []string        `json:"betas,omitempty"`
		Raw     json.RawMessage `json:"raw"`
	}{Version: version, Betas: betas, Raw: request.Raw})
	if err != nil {
		return anthropicapi.Message{}, err
	}
	defer claim.settleInto(context.WithoutCancel(ctx), &resultErr)
	run, err := s.beginRequestRun(ctx, principal, request.Model, []provider.Target{target}, totalTokens, inputTokens, outputTokens, request, admitFullRequest)
	if err != nil {
		return anthropicapi.Message{}, err
	}
	defer run.close()
	attempt, err := s.startAttempt(ctx, run, target, provider.OperationMessages, inputTokens, outputTokens, 0, 0, 1)
	if err != nil {
		return anthropicapi.Message{}, s.exhaustedAttemptsError(err)
	}
	adapter, err := target.NativeMessages(false)
	if err != nil {
		abortErr := attempt.abort("unsupported_feature")
		return anthropicapi.Message{}, gatewayError("unsupported_feature", "native Messages primitive is unavailable", 400, errors.Join(err, abortErr))
	}
	result, providerErr := adapter.MessagesNative(ctx, provider.NativeMessageCall{RequestID: run.requestID, ProviderModel: target.ProviderModel, Version: version, Betas: betas, Payload: payload})
	var message anthropicapi.Message
	var semanticResult semantic.GenerateResult
	var redactionErr error
	if providerErr == nil {
		registry, _ := defaultAnthropicNativeSchemaRegistry()
		identity := nativeIdentity(principal, target, request.Model)
		responseEnvelope, envelopeErr := compatibility.NewNativeResponseEnvelope(registry, target.ProfileID, 1, http.Header{}, result.Payload, identity)
		if envelopeErr != nil {
			providerErr = &provider.Error{Class: provider.ErrorMalformed, Ambiguous: true, Message: "validate native Anthropic response", Cause: envelopeErr}
		} else {
			safePayload, _ := responseEnvelope.PayloadFor(target.ProfileID, 1, compatibility.NativeResponse)
			message, providerErr = anthropicapi.DecodeMessage(safePayload)
			if providerErr == nil {
				// A policy refusal is Halro's verdict on a response the provider
				// served and billed, so it settles the attempt on that usage and
				// answers the caller in its own terms. Folding it into providerErr
				// settled a completed generation at zero — a silent refund of real
				// upstream spend, repeatable by any caller whose prompts elicit
				// matching output. An inspection that could not run is a different
				// answer and stays a provider failure.
				switch inspectErr := s.checkNativeOutboundRedaction(principal, safePayload); {
				case inspectErr == nil:
				case errors.Is(inspectErr, redaction.ErrPolicyRejected):
					redactionErr = inspectErr
				default:
					providerErr = inspectErr
				}
			}
		}
	}
	if message.ID != "" && !message.UsageMissing {
		usage := nativeAnthropicUsage(message.Usage)
		semanticResult.Usage = &usage
	}
	settlement := settlementForResult(semanticResult, providerErr, inputTokens, outputTokens, attempt.pricingTarget, attempt.accounting.ReservationMicrosUSD)
	if err := attempt.finish(providerErr, settlement); err != nil {
		return anthropicapi.Message{}, err
	}
	outcome := "success"
	switch {
	case providerErr != nil:
		outcome = "provider_error"
	case redactionErr != nil:
		outcome = "policy_rejected"
	}
	if err := run.finalize(outcome); err != nil {
		return anthropicapi.Message{}, gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, err)
	}
	if providerErr != nil {
		if claim != nil {
			if _, rateLimited := definitiveRateLimit(providerErr, target); rateLimited {
				claim.retryableRefused = true
			}
		}
		return anthropicapi.Message{}, terminalProviderError(providerErr)
	}
	if redactionErr != nil {
		return anthropicapi.Message{}, gatewayError(
			"sensitive_output_detected", "provider output violated redaction policy", 422, redactionErr,
		)
	}
	message.Model = request.Model
	return message, nil
}

// MessagesCountTokens serves Anthropic's count_tokens. Anthropic does not bill
// it, so it settles at whatever the pinned price charges a request that
// generated nothing — nothing at all under an ordinary per-token price, and the
// operator's fixed per-request fee where one is configured. It still runs the
// whole admission path: authentication, project policy, routing, redaction, and
// a real ledger attempt. The endpoint sends the caller's prompt to the provider
// on the operator's credential, so leaving it off the ledger would put a class
// of provider calls outside the record every other call is held to.
func (s *Service) MessagesCountTokens(ctx context.Context, plaintextKey, version string, betas []string, request anthropicapi.MessageRequest) (anthropicapi.TokenCount, error) {
	if request.Stream {
		return anthropicapi.TokenCount{}, gatewayError("invalid_request_error", "count_tokens does not stream", 400, nil)
	}
	principal, target, envelope, inputTokens, _, err := s.prepareNativeMessages(ctx, plaintextKey, version, betas, request, provider.OperationMessages, false)
	if err != nil {
		return anthropicapi.TokenCount{}, err
	}
	if target.ProfileID != domain.ProfileAnthropicMessages {
		// Only the direct Anthropic profile has a proven count_tokens surface.
		// Bedrock Mantle shares the Messages wire format, but whether it serves
		// this path is not established, and guessing would send the operator's
		// prompt at an endpoint nobody verified.
		return anthropicapi.TokenCount{}, gatewayError("unsupported_feature", "count_tokens requires a direct Anthropic Messages provider profile", 400, nil)
	}
	payload, err := envelope.PayloadFor(target.ProfileID, 1, compatibility.NativeRequest)
	if err != nil {
		return anthropicapi.TokenCount{}, gatewayError("internal_error", "native request payload is unavailable", 500, err)
	}
	if err := s.checkNativeInboundRedaction(principal, payload); err != nil {
		return anthropicapi.TokenCount{}, err
	}
	// Count the prompt for token admission and quote only the fixed request fee.
	run, err := s.beginRequestRun(ctx, principal, request.Model, []provider.Target{target}, inputTokens, 0, 0, request, admitFullRequest)
	if err != nil {
		return anthropicapi.TokenCount{}, err
	}
	defer run.close()
	// Zero prepared tokens: nothing is generated, so there is no span to price.
	// The lease still reserves the floor a metered lease requires.
	attempt, err := s.startAttempt(ctx, run, target, provider.OperationMessages, 0, 0, 0, 0, 1)
	if err != nil {
		return anthropicapi.TokenCount{}, s.exhaustedAttemptsError(err)
	}
	adapter, err := target.NativeTokenCount()
	if err != nil {
		abortErr := attempt.abort("unsupported_feature")
		return anthropicapi.TokenCount{}, gatewayError("unsupported_feature", "native count_tokens primitive is unavailable", 400, errors.Join(err, abortErr))
	}
	result, providerErr := adapter.CountTokensNative(ctx, provider.NativeMessageCall{RequestID: run.requestID, ProviderModel: target.ProviderModel, Version: version, Betas: betas, Payload: payload})
	var count anthropicapi.TokenCount
	var redactionErr error
	if providerErr == nil {
		count, providerErr = anthropicapi.DecodeTokenCount(result.Payload)
		if providerErr == nil {
			// A policy refusal is Halro's verdict, not a provider outage, and it
			// gets the same answer here as on the Messages path.
			switch inspectErr := s.checkNativeOutboundRedaction(principal, result.Payload); {
			case inspectErr == nil:
			case errors.Is(inspectErr, redaction.ErrPolicyRejected):
				redactionErr = inspectErr
			default:
				providerErr = inspectErr
			}
		}
	}
	// The number this endpoint returns is its answer, not a span the provider
	// billed for, so the attempt reports no provider tokens. What it owes is
	// whatever the frozen price charges a request with no span — nothing, unless
	// the operator priced a fixed per-request fee, which a count_tokens call
	// incurs like any other request. Committing a hard zero instead left the
	// settlement inconsistent with the pinned snapshot and stranded the lease.
	settlement := budget.Settlement{Outcome: "success"}
	if providerErr != nil {
		settlement.Outcome = "provider_error"
	} else {
		if redactionErr != nil {
			settlement.Outcome = "policy_rejected"
		}
		setSettlementCost(&settlement, attempt.pricingTarget, attempt.accounting.ReservationMicrosUSD, domain.BilledTokens{})
	}
	if err := attempt.finish(providerErr, settlement); err != nil {
		return anthropicapi.TokenCount{}, err
	}
	if err := run.finalize(settlement.Outcome); err != nil {
		return anthropicapi.TokenCount{}, gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, err)
	}
	if providerErr != nil {
		return anthropicapi.TokenCount{}, terminalProviderError(providerErr)
	}
	if redactionErr != nil {
		return anthropicapi.TokenCount{}, gatewayError(
			"sensitive_output_detected", "provider output violated redaction policy", 422, redactionErr,
		)
	}
	return count, nil
}

func (s *Service) MessagesNativeStream(ctx context.Context, plaintextKey, version string, betas []string, request anthropicapi.MessageRequest, emit func(anthropicapi.RawStreamEvent) error) (streamErr error) {
	if !request.Stream {
		return gatewayError("invalid_request_error", "stream must be true", 400, nil)
	}
	principal, target, envelope, inputTokens, outputTokens, err := s.prepareNativeMessages(ctx, plaintextKey, version, betas, request, provider.OperationMessagesStream, true)
	if err != nil {
		return err
	}
	ctx, cancelProjectLimit := projectStreamContext(ctx, principal.Project)
	defer cancelProjectLimit()
	payload, err := envelope.PayloadFor(target.ProfileID, 1, compatibility.NativeRequest)
	if err != nil {
		return gatewayError("internal_error", "native request payload is unavailable", 500, err)
	}
	if err := s.checkNativeInboundRedaction(principal, payload); err != nil {
		return err
	}
	if !s.redactor.AllowsStreaming(principal.Project.RedactionPolicyID) {
		return gatewayError("streaming_redaction_incompatible", "streaming is disabled by the Project redaction policy", 400, nil)
	}
	streamInspector, err := s.redactor.NewStreamInspector(principal.Project.RedactionPolicyID)
	if err != nil {
		return gatewayError("streaming_redaction_incompatible", "streaming is disabled by the Project redaction policy", 400, err)
	}
	totalTokens, err := addTokens(inputTokens, outputTokens)
	if err != nil {
		return gatewayError("token_limit_exceeded", "requested token count is too large", 400, err)
	}
	ctx, claim, err := s.admitInferenceIdempotency(ctx, principal, []provider.Target{target}, request.Model, struct {
		Version string          `json:"version"`
		Betas   []string        `json:"betas,omitempty"`
		Raw     json.RawMessage `json:"raw"`
	}{Version: version, Betas: betas, Raw: request.Raw})
	if err != nil {
		return err
	}
	defer claim.settleInto(context.WithoutCancel(ctx), &streamErr)
	run, err := s.beginRequestRun(ctx, principal, request.Model, []provider.Target{target}, totalTokens, inputTokens, outputTokens, request, admitFullRequest)
	if err != nil {
		return err
	}
	defer run.close()
	attempt, err := s.startAttempt(ctx, run, target, provider.OperationMessagesStream, inputTokens, outputTokens, 0, 0, 1)
	if err != nil {
		return s.exhaustedAttemptsError(err)
	}
	adapter, err := target.NativeMessages(true)
	if err != nil {
		abortErr := attempt.abort("unsupported_feature")
		return gatewayError("unsupported_feature", "native Messages stream primitive is unavailable", 400, errors.Join(err, abortErr))
	}
	registry, _ := defaultAnthropicNativeSchemaRegistry()
	identity := nativeIdentity(principal, target, request.Model)
	gate := newNativeStreamGate(s, principal.Project.RedactionPolicyID, streamInspector, func(event anthropicapi.RawStreamEvent) error {
		if err := emit(event); err != nil {
			return downstreamWriteError{err: err}
		}
		return nil
	})
	providerErrorEvent := false
	usage, providerErr := adapter.MessagesNativeStream(ctx, provider.NativeMessageCall{RequestID: run.requestID, ProviderModel: target.ProviderModel, Version: version, Betas: betas, Payload: payload}, func(event anthropicapi.RawStreamEvent) error {
		eventEnvelope, envelopeErr := compatibility.NewNativeEventEnvelope(registry, target.ProfileID, 1, http.Header{}, event.Data, identity)
		if envelopeErr != nil {
			return malformedProviderStream("validate native Anthropic event", envelopeErr)
		}
		safePayload, envelopeErr := eventEnvelope.PayloadFor(target.ProfileID, 1, compatibility.NativeEvent)
		if envelopeErr != nil {
			return malformedProviderStream("read native Anthropic event", envelopeErr)
		}
		if event.Type == "message_start" {
			safePayload, envelopeErr = rewriteAnthropicStreamModel(safePayload, request.Model)
			if envelopeErr != nil {
				return malformedProviderStream("rewrite native Anthropic message_start", envelopeErr)
			}
		}
		providerErrorEvent = providerErrorEvent || event.Type == "error"
		return gate.Accept(event, safePayload)
	})
	if providerErr == nil {
		// Closing the inspector is what confirms the suffix each channel was still
		// withholding; the events waiting on it are released here or never.
		providerErr = gate.Finish()
	}
	emitted := gate.emitted
	observedOutputBytes := gate.observedOutputBytes
	semanticUsage := (*semantic.Usage)(nil)
	if usage != nil {
		converted := nativeAnthropicUsage(*usage)
		semanticUsage = &converted
	}
	if providerErr != nil && errors.Is(context.Cause(ctx), errProjectStreamDurationExceeded) {
		attempt.projectDeadlineExceeded = true
	}
	settlement := streamSettlement(semanticUsage, providerErr, emitted, inputTokens, outputTokens,
		estimateOutputFromBytes(observedOutputBytes), attempt.pricingTarget, attempt.accounting.ReservationMicrosUSD)
	if err := attempt.finish(providerErr, settlement); err != nil {
		return err
	}
	outcome := "success"
	if providerErr != nil {
		outcome = "provider_error"
	}
	if errors.Is(providerErr, redaction.ErrPolicyRejected) {
		outcome = "policy_rejected"
	}
	if err := run.finalize(outcome); err != nil {
		return gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, err)
	}
	if providerErr != nil {
		if claim != nil && !emitted {
			if _, rateLimited := definitiveRateLimit(providerErr, target); rateLimited {
				claim.retryableRefused = true
			}
		}
		if providerErrorEvent {
			// The provider-native error event has already been delivered using
			// Anthropic's schema; returning another error would duplicate it.
			return nil
		}
		if emitted {
			return &provider.Error{Class: provider.ErrorMalformed, Ambiguous: true, Message: "native Anthropic stream failed after payload", Cause: providerErr}
		}
		return terminalProviderError(providerErr)
	}
	return nil
}

// A protocol error while consuming an accepted stream cannot establish
// that the provider did no work, even before the first downstream byte.
func malformedProviderStream(message string, cause error) error {
	return &provider.Error{Class: provider.ErrorMalformed, Ambiguous: true, Message: message, Cause: cause}
}

func rewriteAnthropicStreamModel(payload json.RawMessage, publicModel string) (json.RawMessage, error) {
	var event map[string]json.RawMessage
	if err := json.Unmarshal(payload, &event); err != nil {
		return nil, err
	}
	var message map[string]json.RawMessage
	if err := json.Unmarshal(event["message"], &message); err != nil {
		return nil, err
	}
	if message == nil {
		return nil, errors.New("Anthropic message_start requires a message object")
	}
	encodedModel, _ := json.Marshal(publicModel)
	message["model"] = encodedModel
	encodedMessage, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	event["message"] = encodedMessage
	return json.Marshal(event)
}

// allowsAnthropicBetas fails closed on any token a connection has not been
// configured to forward.
func allowsAnthropicBetas(target provider.Target, betas []string) bool {
	for _, beta := range betas {
		if !slices.Contains(target.AllowedAnthropicBetas, beta) {
			return false
		}
	}
	return true
}

func (s *Service) prepareNativeMessages(ctx context.Context, plaintextKey, version string, betas []string, request anthropicapi.MessageRequest, operation provider.Operation, samples bool) (auth.AuthResult, provider.Target, *compatibility.NativeEnvelope, int64, int64, error) {
	principal, targets, err := s.resolveRequest(ctx, plaintextKey, request.Model, operation, "model route does not support native Anthropic Messages")
	if err != nil {
		return auth.AuthResult{}, provider.Target{}, nil, 0, 0, err
	}
	targets = slices.DeleteFunc(targets, func(target provider.Target) bool {
		return !isNativeAnthropicProfile(target.ProfileID, target.AccessSurface)
	})
	if len(targets) == 0 {
		return auth.AuthResult{}, provider.Target{}, nil, 0, 0, gatewayError("unsupported_feature", "native mode requires an Anthropic Messages provider profile", 400, nil)
	}
	// Native requests carry requirements too — a schema-backed output_config
	// needs JSON mode, a web_search tool needs the connection to have accepted
	// upstream egress. Filtering here is what makes those requirements load
	// bearing; deriving them only inside the governance envelope, which is built
	// for an already-chosen target, left them as decoration.
	requirements := anthropicwire.NativeRequirements(request)
	nativeCandidates := targets
	targets = filterSemanticCapabilities(targets, requirements)
	if len(targets) == 0 {
		return auth.AuthResult{}, provider.Target{}, nil, 0, 0, s.unservableError(
			"model route does not support the requested Anthropic Messages capabilities",
			missingCapabilities(nativeCandidates, requirements),
		)
	}
	// Native mode forwards the caller's bytes, so a sampling or thinking setting the exact
	// Claude model refuses would otherwise be found out upstream, after the
	// budget is reserved and with no fallback. Judged per target because two
	// deployments behind one alias can be different Claude generations.
	//
	// count_tokens samples nothing, so it is not judged: refusing a member there
	// would only refuse a caller reusing its Messages body.
	if samples {
		sampling, err := anthropicwire.NativeSampling(request)
		if err != nil {
			return auth.AuthResult{}, provider.Target{}, nil, 0, 0, gatewayError("invalid_request_error", "native request is not a JSON object", 400, err)
		}
		var thinking struct {
			Type string `json:"type"`
		}
		if len(request.Thinking) > 0 {
			if err := json.Unmarshal(request.Thinking, &thinking); err != nil {
				return auth.AuthResult{}, provider.Target{}, nil, 0, 0, gatewayError("invalid_request_error", "invalid thinking object", 400, err)
			}
		}
		var effort string
		if request.OutputConfig != nil {
			effort = request.OutputConfig.Effort
		}
		reasons := newReasonSet()
		targets = slices.DeleteFunc(slices.Clone(targets), func(target provider.Target) bool {
			refused := compatibility.AnthropicSamplingUnsupportedFields(target.ProfileID, target.ProviderModel, sampling)
			refused = append(refused, compatibility.AnthropicThinkingUnsupportedFields(target.ProfileID, target.ProviderModel, thinking.Type, effort)...)
			reasons.addAll(refused)
			return len(refused) > 0
		})
		if len(targets) == 0 {
			return auth.AuthResult{}, provider.Target{}, nil, 0, 0, s.unservableError(
				"model route does not support the requested Anthropic Messages sampling or thinking parameters",
				reasons.values,
			)
		}
	}
	// The beta allowlist is per connection, so it is checked once a target is
	// chosen and before any provider work — an unaccepted beta costs nothing —
	// and before the envelope, which has to record the headers actually sent.
	targets = slices.DeleteFunc(targets, func(target provider.Target) bool {
		return !allowsAnthropicBetas(target, betas)
	})
	if len(targets) == 0 {
		return auth.AuthResult{}, provider.Target{}, nil, 0, 0, gatewayError("unsupported_feature", "anthropic-beta is not enabled for any connection behind this model", 400, nil)
	}
	target := targets[0]
	registry, err := defaultAnthropicNativeSchemaRegistry()
	if err != nil {
		return auth.AuthResult{}, provider.Target{}, nil, 0, 0, gatewayError("internal_error", "native schema is unavailable", 500, err)
	}
	envelope, err := compatibility.NewNativeEnvelope(registry, target.ProfileID, 1, anthropicwire.NativeHeaders(version, betas), request.Raw, nativeIdentity(principal, target, request.Model))
	if err != nil {
		return auth.AuthResult{}, provider.Target{}, nil, 0, 0, gatewayError("invalid_request_error", "native request failed schema validation", 400, err)
	}
	governance := envelope.Governance()
	inputTokens, outputTokens := governance.EstimatedInputTokens, governance.EstimatedOutputTokens
	if principal.Project.MaxInputTokens > 0 && inputTokens > principal.Project.MaxInputTokens {
		return auth.AuthResult{}, provider.Target{}, nil, 0, 0, gatewayError("token_limit_exceeded", "estimated input tokens exceed the project limit", 400, nil)
	}
	if principal.Project.MaxOutputTokens > 0 && outputTokens > principal.Project.MaxOutputTokens {
		return auth.AuthResult{}, provider.Target{}, nil, 0, 0, gatewayError("token_limit_exceeded", "requested output tokens exceed the project limit", 400, nil)
	}
	if len(filterTokenCapabilities([]provider.Target{target}, inputTokens, outputTokens)) == 0 {
		return auth.AuthResult{}, provider.Target{}, nil, 0, 0, gatewayError("token_limit_exceeded", "request exceeds the model deployment token limits", 400, nil)
	}
	return principal, target, envelope, inputTokens, outputTokens, nil
}

func isNativeAnthropicProfile(profileID domain.ProviderProfileID, surface domain.AccessSurface) bool {
	return profileID == domain.ProfileAnthropicMessages && surface == domain.SurfaceAnthropic ||
		profileID == domain.ProfileBedrockMantleAnthropicMessages && surface == domain.SurfaceBedrockMantle ||
		profileID == domain.ProfileMiniMaxAnthropicMessages && surface == domain.SurfaceMiniMax ||
		profileID == domain.ProfileKimiAnthropicMessages && surface == domain.SurfaceKimi
}

func nativeIdentity(principal auth.AuthResult, target provider.Target, model string) compatibility.NativeIdentity {
	return compatibility.NativeIdentity{ProjectID: principal.Project.ID, PrincipalID: principal.Key.ID, CredentialRef: "cred_" + target.ProviderID, RouteID: target.ID, RequestedModel: model}
}

// checkNativeInboundRedaction inspects the exact bytes that will travel
// upstream. It walks the raw payload rather than a portable projection because
// a projection can only carry what the canonical model models: every field
// outside it — metadata, service_tier, top_k, and anything a newer Anthropic
// release adds — reached the provider uninspected. Walking the payload keeps
// the inspection surface equal to the accepted surface, which is the invariant
// that lets the accepted surface grow without opening a redaction hole.
func (s *Service) checkNativeInboundRedaction(principal auth.AuthResult, payload json.RawMessage) error {
	err := s.redactor.InspectJSON(principal.Project.RedactionPolicyID, "inbound", payload)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, redaction.ErrMalformedJSON):
		return gatewayError("invalid_request_error", "native request cannot be inspected safely", 400, err)
	case errors.Is(err, redaction.ErrRewriteRequired):
		return gatewayError("native_redaction_incompatible", "native payload would require rewriting", 400, err)
	default:
		return gatewayError("sensitive_data_detected", "request contains secret material", 400, err)
	}
}

// checkNativeOutboundRedaction mirrors the inbound walk over the response the
// client is about to receive. Thinking blocks are inspected here rather than
// projected away: the old exclusion existed because the portable result model
// had nowhere to put them, not because model reasoning is exempt from the
// outbound secret baseline.
func (s *Service) checkNativeOutboundRedaction(principal auth.AuthResult, payload json.RawMessage) error {
	err := s.inspectOutboundJSON(principal.Project.RedactionPolicyID, payload)
	if errors.Is(err, redaction.ErrMalformedJSON) {
		return &provider.Error{Class: provider.ErrorMalformed, Ambiguous: true, Message: "native response cannot be inspected safely", Cause: err}
	}
	return err
}

// inspectOutboundJSON is the stateless half of outbound inspection, shared by
// the unary response and by whole stream events. It deliberately walks opaque
// values too (thinking signatures, redacted_thinking data): exempting a field
// would require the schema knowledge this design removes, and a uniform walk is
// what keeps the inspected surface equal to the accepted surface.
func (s *Service) inspectOutboundJSON(policyID string, payload json.RawMessage) error {
	err := s.redactor.InspectJSON(policyID, "outbound", payload)
	if err == nil || errors.Is(err, redaction.ErrMalformedJSON) {
		return err
	}
	return errors.Join(redaction.ErrPolicyRejected, err)
}

// nativeStreamGate is the outbound baseline for a stream Halro forwards byte
// for byte.
//
// It exists because the ordinary stream redactor cannot answer the question
// native mode has to ask. That redactor withholds the trailing max-match-width
// bytes of each channel so a pattern split across two provider chunks cannot be
// delivered half-redacted, and it returns the redacted prefix; comparing that
// prefix against the fragment that produced it always differs, which is not a
// verdict about the policy. Native streaming was gated on exactly that
// comparison, so every delta carrying text was refused — the mode has never
// worked on real payloads, and the repository's only native streaming test used
// signature_delta, which carries none.
//
// The gate inverts the arrangement: the inspector reports how many bytes of each
// channel are confirmed unchanged, and an event is released only once every byte
// of text it carries falls inside that confirmed span. Events therefore queue
// briefly — bounded by the widest rule, not by the block — and an event whose
// text turns out to need rewriting is never emitted at all.
const (
	maxNativeStreamQueueEvents = 1024
	maxNativeStreamQueueBytes  = 4 << 20
)

type nativeStreamGate struct {
	inspector           *redaction.StreamInspector
	policyID            string
	service             *Service
	emit                func(anthropicapi.RawStreamEvent) error
	queue               []gatedStreamEvent
	queuedBytes         int64
	pushed              map[string]int64
	confirmed           map[string]int64
	observedOutputBytes int64
	emitted             bool
}

type gatedStreamEvent struct {
	event   anthropicapi.RawStreamEvent
	channel string
	need    int64
}

type nativeStreamDelta struct {
	Index *int `json:"index"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		Thinking    string `json:"thinking"`
	} `json:"delta"`
}

func newNativeStreamGate(service *Service, policyID string, inspector *redaction.StreamInspector, emit func(anthropicapi.RawStreamEvent) error) *nativeStreamGate {
	return &nativeStreamGate{
		inspector: inspector, policyID: policyID, service: service, emit: emit,
		pushed: make(map[string]int64), confirmed: make(map[string]int64),
	}
}

// Accept inspects one event and releases whatever the inspection has now
// confirmed. Order is preserved: a queued event never overtakes one in front of
// it, so a content_block_stop cannot reach the client before the deltas it ends.
func (g *nativeStreamGate) Accept(event anthropicapi.RawStreamEvent, payload json.RawMessage) error {
	channel, text, err := nativeDeltaChannel(event, payload)
	if err != nil {
		return err
	}
	switch {
	case channel != "":
		g.observedOutputBytes += int64(len(text))
		confirmed, err := g.inspector.Push(channel, strings.HasSuffix(channel, ":input_json_delta"), text)
		if err != nil {
			return err
		}
		g.pushed[channel] += int64(len(text))
		g.confirmed[channel] = confirmed
		if err := g.enqueue(gatedStreamEvent{event: anthropicapi.RawStreamEvent{Type: event.Type, Data: payload}, channel: channel, need: g.pushed[channel]}); err != nil {
			return err
		}
	default:
		// Every event that is not incremental text arrives whole, so it gets the
		// same raw-JSON walk the unary path uses. Without it a content_block_start
		// carrying a block type Halro does not model would reach the client
		// uninspected — the hole that widening the accepted block set would open.
		if err := g.service.inspectOutboundJSON(g.policyID, payload); err != nil {
			return err
		}
		if event.Type == "content_block_stop" {
			// The block is complete, so its channels can be closed and their
			// withheld suffixes confirmed. Doing it before queuing this event is
			// what lets the deltas ahead of it drain in the same pass.
			if err := g.closeBlock(payload); err != nil {
				return err
			}
		}
		if err := g.enqueue(gatedStreamEvent{event: anthropicapi.RawStreamEvent{Type: event.Type, Data: payload}}); err != nil {
			return err
		}
	}
	return g.drain()
}

func (g *nativeStreamGate) enqueue(item gatedStreamEvent) error {
	nextBytes := g.queuedBytes + int64(len(item.event.Data))
	if len(g.queue) >= maxNativeStreamQueueEvents || nextBytes > maxNativeStreamQueueBytes {
		return &provider.Error{
			Class:     provider.ErrorMalformed,
			Ambiguous: true,
			Message:   "native stream exceeded outbound inspection buffer limit",
		}
	}
	g.queue = append(g.queue, item)
	g.queuedBytes = nextBytes
	return nil
}

// Finish closes every open channel and releases what that confirms. A stream
// that ends without it leaves each channel's withheld suffix uninspected, which
// is the same leak as not inspecting at all.
func (g *nativeStreamGate) Finish() error {
	if err := g.inspector.Finish(); err != nil {
		return err
	}
	for channel := range g.pushed {
		g.confirmed[channel] = g.inspector.Confirmed(channel)
	}
	if err := g.drain(); err != nil {
		return err
	}
	if len(g.queue) > 0 {
		return redaction.ErrPolicyRejected
	}
	return nil
}

func (g *nativeStreamGate) closeBlock(payload json.RawMessage) error {
	var event struct {
		Index *int `json:"index"`
	}
	if json.Unmarshal(payload, &event) != nil || event.Index == nil {
		return nil
	}
	prefix := strconv.Itoa(*event.Index) + ":"
	closed, err := g.inspector.CloseGroup(prefix)
	if err != nil {
		return err
	}
	for _, channel := range closed {
		g.confirmed[channel] = g.inspector.Confirmed(channel)
	}
	return nil
}

func (g *nativeStreamGate) drain() error {
	for len(g.queue) > 0 {
		head := g.queue[0]
		if head.channel != "" && g.confirmed[head.channel] < head.need {
			return nil
		}
		g.queue[0] = gatedStreamEvent{}
		g.queue = g.queue[1:]
		g.queuedBytes -= int64(len(head.event.Data))
		if g.queuedBytes < 0 {
			g.queuedBytes = 0
		}
		if err := g.emit(head.event); err != nil {
			return err
		}
		g.emitted = true
	}
	if len(g.queue) == 0 {
		g.queue = g.queue[:0]
	}
	return nil
}

// nativeDeltaChannel names the logical text stream an event contributes to, or
// returns an empty name for an event that carries no incremental text. The name
// is scoped by content block index because two blocks stream independently and a
// pattern cannot span them.
func nativeDeltaChannel(event anthropicapi.RawStreamEvent, payload json.RawMessage) (string, string, error) {
	if event.Type != "content_block_delta" {
		return "", "", nil
	}
	var value nativeStreamDelta
	if json.Unmarshal(payload, &value) != nil || value.Index == nil {
		return "", "", redaction.ErrPolicyRejected
	}
	var text string
	switch value.Delta.Type {
	case "text_delta":
		text = value.Delta.Text
	case "input_json_delta":
		text = value.Delta.PartialJSON
	case "thinking_delta":
		text = value.Delta.Thinking
	default:
		// signature_delta and any delta shape a later release adds carry no text
		// Halro can inspect incrementally; they take the whole-event walk instead
		// of passing through unlooked-at.
		return "", "", nil
	}
	if text == "" {
		return "", "", nil
	}
	return strconv.Itoa(*value.Index) + ":" + value.Delta.Type, text, nil
}

func (s *Service) ChatStream(
	ctx context.Context,
	plaintextKey string,
	request openaiapi.ChatCompletionRequest,
	emit func(openaiapi.ChatCompletionResponse) error,
) error {
	return s.chatStream(ctx, plaintextKey, request, emit, nil)
}

// chatStream keeps facade-specific completion inside the request lifecycle.
// A portable facade may need to synthesize its terminal wire event after the
// provider stream ends; that event must be delivered before RequestFinalized
// records success, while the already-completed provider attempt keeps its real
// settlement and is never retried.
func (s *Service) chatStream(
	ctx context.Context,
	plaintextKey string,
	request openaiapi.ChatCompletionRequest,
	emit func(openaiapi.ChatCompletionResponse) error,
	complete func() error,
	source ...semantic.Source,
) error {
	if !request.Stream {
		return gatewayError("invalid_request_error", "stream must be true", 400, nil)
	}
	canonical, err := openaiwire.DecodeGenerate(request)
	if err != nil {
		return gatewayError("invalid_request_error", "request cannot be represented safely", 400, err)
	}
	if len(source) > 0 {
		canonical.Source = source[0]
	}
	return s.generateStream(ctx, plaintextKey, request.Model, canonical, emit, complete)
}

// generateStream is generate's streaming twin on the way in: every facade
// decodes its own wire form and hands the semantic request here.
//
// On the way out it is still Chat-shaped. The stream redactor rewrites Chat
// chunks across chunk boundaries, and moving it to semantic events is its own
// change with its own risk — so the chunks a caller receives are rendered here
// and a Responses caller translates them, as it did before. What is fixed is
// the request side: a streaming Responses request no longer has to survive
// being written as a Chat request first.
// projectStreamContext narrows a stream to its Project's max_stream_duration
// when one is set. gateway.stream_max_duration bounds every stream from the
// handler already, so the shorter of the two applies, and zero leaves only
// that one. The Project's value was stored, shown and edited in the console
// and enforced nowhere before this.
func projectStreamContext(ctx context.Context, project domain.Project) (context.Context, context.CancelFunc) {
	if project.MaxStreamDuration <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeoutCause(ctx, project.MaxStreamDuration, errProjectStreamDurationExceeded)
}

func (s *Service) generateStream(
	ctx context.Context,
	plaintextKey string,
	publicModel string,
	canonical semantic.GenerateRequest,
	emit func(openaiapi.ChatCompletionResponse) error,
	complete func() error,
) (streamErr error) {
	principal, err := s.authorizeRequest(ctx, plaintextKey, publicModel)
	if err != nil {
		return err
	}
	targets, exists := s.registry.ResolveConfiguredCandidatesFor(publicModel, provider.OperationChatStream)
	if !exists {
		return gatewayError("model_not_found", "model route was not found", 404, nil)
	}
	if len(targets) == 0 {
		return gatewayError("unsupported_feature", "model route does not support streaming", 400, nil)
	}
	ctx, cancelProjectLimit := projectStreamContext(ctx, principal.Project)
	defer cancelProjectLimit()
	idempotencyAdmitted := false
	fingerprintRequest := canonical
	defer func() {
		if streamErr != nil && !idempotencyAdmitted {
			if repeat := s.inferenceRepeatRefusal(ctx, principal, publicModel, fingerprintRequest); repeat != nil {
				streamErr = repeat
			}
		}
	}()
	outputTokens, err := resolveOutputLimit(&canonical, principal.Project.MaxOutputTokens)
	if err != nil {
		return err
	}
	candidates := targets
	targets = filterSemanticCapabilities(targets, canonical.Requirements)
	targets = filterGenerateProfileCompatibility(targets, canonical)
	targets = filterUnrenderableReasoning(targets, canonical)
	targets = filterPrimitiveTargets(targets, provider.OperationChatStream)
	if len(targets) == 0 {
		return s.unservableError(
			"model route does not support the requested chat capabilities",
			unservableReasons(candidates, canonical, provider.OperationChatStream),
		)
	}
	if !s.redactor.AllowsStreaming(principal.Project.RedactionPolicyID) {
		return gatewayError(
			"streaming_redaction_incompatible",
			"streaming is disabled by the Project redaction policy",
			400, nil,
		)
	}
	canonical, err = s.redactor.ProcessInboundGenerate(principal.Project.RedactionPolicyID, canonical)
	if err != nil {
		return gatewayError("sensitive_data_detected", "request contains secret material", 400, err)
	}
	if err := redactionPreservedRequirements(canonical); err != nil {
		return gatewayError("sensitive_data_detected", "redacted request no longer matches the route it was filtered against", 400, err)
	}
	inputTokens := estimateGenerateInputTokens(canonical.EstimatedInputBytes(), canonical)
	if principal.Project.MaxInputTokens > 0 && inputTokens > principal.Project.MaxInputTokens {
		return gatewayError("token_limit_exceeded", "estimated input tokens exceed the project limit", 400, nil)
	}
	totalTokens, err := addTokens(inputTokens, outputTokens)
	if err != nil {
		return gatewayError("token_limit_exceeded", "requested token count is too large", 400, err)
	}
	targets = filterTokenCapabilities(targets, inputTokens, outputTokens/candidateCount(canonical))
	if len(targets) == 0 {
		return gatewayError("token_limit_exceeded", "request exceeds the model deployment token limits", 400, nil)
	}
	configuredCount := len(targets)
	var failures generationFailures
	now := s.now()
	var blocked map[string]routegate.Refusal
	targets, blocked = s.routes.FilterWithRefusals(targets, now)
	for targetID, refusal := range blocked {
		failures.record(targetID, refusal, now)
	}
	if len(targets) == 0 {
		return failures.suspendedError(configuredCount, now)
	}
	targets = s.registry.OrderEligibleCandidates(publicModel, targets)
	// Before a single byte is written, so a repeat is an ordinary HTTP refusal
	// rather than an error event inside a stream the caller has already been
	// told is starting.
	idempotencyAdmitted = true
	ctx, claim, err := s.admitInferenceIdempotency(ctx, principal, targets, publicModel, fingerprintRequest)
	if err != nil {
		return err
	}
	defer claim.settleInto(context.WithoutCancel(ctx), &streamErr)
	run, err := s.beginRequestRun(ctx, principal, publicModel, targets, totalTokens, inputTokens, outputTokens, canonical, admitFullRequest)
	if err != nil {
		return err
	}
	defer run.close()
	requestID := run.requestID
	var lastErr, lastOtherErr error
	totalAttempts := 0
	allDispatchesRateLimited := true
	emitted := false
	for targetIndex, target := range targets {
		for targetTry := 0; targetTry < s.maxAttemptsPerTarget && totalAttempts < s.maxAttempts; targetTry++ {
			if ctx.Err() != nil {
				lastErr = ctx.Err()
				break
			}
			if totalAttempts > 0 {
				var previous error
				if targetTry > 0 {
					var upstream *provider.Error
					_, rateLimited := definitiveRateLimit(lastErr, target)
					if rateLimited || (errors.As(lastErr, &upstream) && upstream.RetryAfter > s.retryMaxDelay) {
						break
					}
					previous = lastErr
				}
				if err := s.waitRetry(ctx, totalAttempts-1, previous); err != nil {
					lastErr = err
					break
				}
			}
			attempt, err := s.startAttempt(
				ctx, run, target, provider.OperationChatStream, inputTokens, outputTokens,
				targetIndex, targetTry, totalAttempts+1,
			)
			if err != nil {
				var fatal *Error
				if errors.As(err, &fatal) {
					return fatal
				}
				if errors.Is(err, budget.ErrExceeded) || errors.Is(err, budget.ErrRunExceeded) {
					return s.exhaustedAttemptsError(err)
				}
				lastErr = err
				var suspended *routegate.SuspendedError
				if errors.As(err, &suspended) {
					failures.record(target.ID, suspended.Refusal, s.now())
				} else {
					lastOtherErr = err
				}
				break
			}
			totalAttempts++
			attemptEmitted := false
			attemptObservedOutputBytes := int64(0)
			streamRedactor, streamErr := s.redactor.NewStream(
				principal.Project.RedactionPolicyID,
			)
			if streamErr != nil {
				abortErr := attempt.abort("policy_rejected")
				return gatewayError(
					"streaming_redaction_incompatible",
					"streaming is disabled by the Project redaction policy",
					400, errors.Join(streamErr, abortErr),
				)
			}
			semanticStream := semantic.NewStreamValidator()
			generation, resolveErr := target.Generation(provider.OperationChatStream)
			if resolveErr != nil {
				abortErr := attempt.abort("unsupported_feature")
				return gatewayError("unsupported_feature", "generation primitive is unavailable", 400, errors.Join(resolveErr, abortErr))
			}
			semanticUsage, providerErr := generation.GenerateStream(ctx, provider.GenerateCall{
				RequestID: requestID, ProviderModel: target.ProviderModel, CanonicalModelRef: target.CanonicalModelRef, Request: canonical,
			}, func(event semantic.Event) error {
				if validationErr := semanticStream.Accept(event); validationErr != nil {
					return malformedProviderStream("validate provider stream event", validationErr)
				}
				chunk, conversionErr := openaiwire.RenderEvent(event)
				if conversionErr != nil {
					return malformedProviderStream("render provider stream event", conversionErr)
				}
				attemptObservedOutputBytes += deliveredChunkBytes(chunk)
				chunks, redactionErr := streamRedactor.Process(chunk)
				if redactionErr != nil {
					return redactionErr
				}
				for _, safeChunk := range chunks {
					safeChunk.Model = publicModel
					if err := emit(safeChunk); err != nil {
						return downstreamWriteError{err: err}
					}

					attemptEmitted = true
					emitted = true
				}
				return nil
			})
			if providerErr == nil {
				// A wire terminator alone (e.g. [DONE]) can satisfy the adapter
				// without proving the accepted request produced a valid result.
				if err := semanticStream.Finalize(canonical.IncludeUsage); err != nil {
					providerErr = malformedProviderStream("validate completed provider stream", err)
				}
			}
			if providerErr == nil {
				var chunks []openaiapi.ChatCompletionResponse
				chunks, providerErr = streamRedactor.Flush()
				for _, safeChunk := range chunks {
					if providerErr != nil {
						break
					}
					safeChunk.Model = publicModel
					if emitErr := emit(safeChunk); emitErr != nil {
						providerErr = downstreamWriteError{err: emitErr}
						break
					}
					attemptEmitted = true
					emitted = true
				}
			}
			if providerErr != nil && errors.Is(context.Cause(ctx), errProjectStreamDurationExceeded) {
				attempt.projectDeadlineExceeded = true
			}
			settlement := streamSettlement(
				semanticUsage, providerErr, attemptEmitted, inputTokens, outputTokens,
				estimateOutputFromBytes(attemptObservedOutputBytes),
				attempt.pricingTarget, attempt.accounting.ReservationMicrosUSD,
			)
			if err := attempt.finish(providerErr, settlement); err != nil {
				return err
			}
			if providerErr == nil {
				if complete != nil {
					if completeErr := complete(); completeErr != nil {
						if finalizeErr := run.finalize("provider_error"); finalizeErr != nil {
							return gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, errors.Join(completeErr, finalizeErr))
						}
						return completeErr
					}
				}
				if err := run.finalize("success"); err != nil {
					return gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, err)
				}
				return nil
			}
			lastErr = providerErr
			upstream, rateLimited := definitiveRateLimit(providerErr, target)
			allDispatchesRateLimited = allDispatchesRateLimited && rateLimited && !emitted
			if rateLimited && !emitted {
				now := s.now()
				refusal := routegate.Refusal{Kind: routegate.RefusalRateLimited, RetryAfter: min(upstream.RetryAfter, routegate.MaxUpstreamRetryAfter)}
				if blocked, ok := s.routes.Blocked(target, now); ok && (upstream.RetryAfter > 0 || blocked.Kind != routegate.RefusalRateLimited) {
					refusal = blocked
				}
				failures.record(target.ID, refusal, now)
			} else {
				lastOtherErr = providerErr
				failures.record(target.ID, routegate.Refusal{}, time.Time{})
			}
			// `emitted` first, and it is not a performance shortcut: once the
			// client has seen response bytes, no failure whatsoever moves this
			// request to another upstream. Everything after it is the same walk
			// rule the unary paths use — a streaming caller that was refused
			// before the first byte is in exactly the position a unary one is.
			if emitted || !walkOn(providerErr, attempt) {
				outcome := "provider_error"
				if errors.Is(providerErr, redaction.ErrPolicyRejected) {
					outcome = "policy_rejected"
				}
				if err := run.finalize(outcome); err != nil {
					return gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, err)
				}
				if errors.Is(providerErr, redaction.ErrPolicyRejected) {
					return gatewayError(
						"sensitive_output_detected", "provider output violated redaction policy", 422,
						providerErr,
					)
				}
				return terminalProviderError(providerErr)
			}
		}
		if totalAttempts >= s.maxAttempts || emitted || ctx.Err() != nil {
			break
		}
	}
	if err := run.finalize("provider_error"); err != nil {
		return gatewayError("accounting_unavailable", "request accounting could not be finalized", 503, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if retryAfter, allRateLimited := failures.allRateLimited(configuredCount, s.now()); allRateLimited {
		if claim != nil && totalAttempts > 0 && allDispatchesRateLimited {
			claim.retryableRefused = true
		}
		return upstreamRateLimitError(retryAfter)
	}
	var upstream *provider.Error
	if errors.Is(lastErr, routegate.ErrSuspended) || (errors.As(lastErr, &upstream) && upstream.Class == provider.ErrorRateLimit) {
		if lastOtherErr != nil {
			return s.exhaustedAttemptsError(lastOtherErr)
		}
		if refusal, ok := failures.otherSuspension(s.now()); ok {
			return suspendedAliasError(refusal)
		}
	}
	failure := s.exhaustedAttemptsError(lastErr)
	var mapped *Error
	if claim != nil && totalAttempts > 0 && allDispatchesRateLimited &&
		errors.As(failure, &mapped) && mapped.Code == "provider_rate_limit" {
		claim.retryableRefused = true
	}
	return failure
}

func (s *Service) Embeddings(
	ctx context.Context,
	plaintextKey string,
	request openaiapi.EmbeddingRequest,
) (_ openaiapi.EmbeddingResponse, embeddingErr error) {
	principal, err := s.authorizeRequest(ctx, plaintextKey, request.Model)
	if err != nil {
		return openaiapi.EmbeddingResponse{}, err
	}
	targets, exists := s.registry.ResolveConfiguredCandidatesFor(request.Model, provider.OperationEmbeddings)
	if !exists {
		return openaiapi.EmbeddingResponse{}, gatewayError("model_not_found", "model route was not found", 404, nil)
	}
	if len(targets) == 0 {
		return openaiapi.EmbeddingResponse{}, gatewayError("unsupported_feature", "model route does not support embeddings", 400, nil)
	}
	// Fingerprinted on the request as the caller sent it, before redaction: two
	// bodies that differ only in what a policy rewrites are still two different
	// requests, and a key reused across them has to be refused.
	idempotencyAdmitted := false
	fingerprintRequest := request
	defer func() {
		if embeddingErr != nil && !idempotencyAdmitted {
			if repeat := s.inferenceRepeatRefusal(ctx, principal, request.Model, fingerprintRequest); repeat != nil {
				embeddingErr = repeat
			}
		}
	}()
	request, err = s.redactor.ProcessInboundEmbedding(
		principal.Project.RedactionPolicyID, request,
	)
	if err != nil {
		return openaiapi.EmbeddingResponse{}, gatewayError("sensitive_data_detected", "request contains secret material", 400, err)
	}
	canonical, err := openaiwire.DecodeEmbedding(request)
	if err != nil {
		return openaiapi.EmbeddingResponse{}, gatewayError("invalid_request_error", "embedding request cannot be represented safely", 400, err)
	}
	targets = filterPrimitiveTargets(targets, provider.OperationEmbeddings)
	targets = filterEmbeddingProfileCompatibility(targets, canonical)
	if len(targets) == 0 {
		return openaiapi.EmbeddingResponse{}, gatewayError("unsupported_feature", "model route cannot represent the requested embedding fields", 400, nil)
	}
	inputTokens := request.EstimatedInputTokens()
	if principal.Project.MaxInputTokens > 0 && inputTokens > principal.Project.MaxInputTokens {
		return openaiapi.EmbeddingResponse{}, gatewayError("token_limit_exceeded", "estimated input tokens exceed the project limit", 400, nil)
	}
	targets = filterTokenCapabilities(targets, inputTokens, 0)
	if len(targets) == 0 {
		return openaiapi.EmbeddingResponse{}, gatewayError("token_limit_exceeded", "request exceeds the model deployment token limits", 400, nil)
	}
	configuredCount := len(targets)
	var failures generationFailures
	now := s.now()
	var blocked map[string]routegate.Refusal
	targets, blocked = s.routes.FilterWithRefusals(targets, now)
	for targetID, refusal := range blocked {
		failures.record(targetID, refusal, now)
	}
	if len(targets) == 0 {
		return openaiapi.EmbeddingResponse{}, failures.suspendedError(configuredCount, now)
	}
	targets = s.registry.OrderEligibleCandidates(request.Model, targets)
	for i := range targets {
		targets[i].OrdinaryInputEstimate = true
	}
	idempotencyAdmitted = true
	ctx, claim, err := s.admitInferenceIdempotency(ctx, principal, targets, request.Model, fingerprintRequest)
	if err != nil {
		return openaiapi.EmbeddingResponse{}, err
	}
	defer claim.settleInto(context.WithoutCancel(ctx), &embeddingErr)
	run, err := s.beginRequestRun(ctx, principal, request.Model, targets, inputTokens, inputTokens, 0, request, admitFullRequest)
	if err != nil {
		return openaiapi.EmbeddingResponse{}, err
	}
	defer run.close()
	requestID := run.requestID
	var lastErr, lastOtherErr error
	attemptCount := 0
	allDispatchesRateLimited := true
	for targetIndex, target := range targets {
		for targetTry := 0; targetTry < s.maxAttemptsPerTarget && attemptCount < s.maxAttempts; targetTry++ {
			if ctx.Err() != nil {
				lastErr = ctx.Err()
				break
			}
			if attemptCount > 0 {
				var previous error
				if targetTry > 0 {
					var upstream *provider.Error
					_, rateLimited := definitiveRateLimit(lastErr, target)
					if rateLimited || (errors.As(lastErr, &upstream) && upstream.RetryAfter > s.retryMaxDelay) {
						break
					}
					previous = lastErr
				}
				if err := s.waitRetry(ctx, attemptCount-1, previous); err != nil {
					lastErr = err
					break
				}
			}
			attempt, err := s.startAttempt(
				ctx, run, target, provider.OperationEmbeddings, inputTokens, 0,
				targetIndex, targetTry, attemptCount+1,
			)
			if err != nil {
				var fatal *Error
				if errors.As(err, &fatal) {
					return openaiapi.EmbeddingResponse{}, fatal
				}
				if errors.Is(err, budget.ErrExceeded) || errors.Is(err, budget.ErrRunExceeded) {
					return openaiapi.EmbeddingResponse{}, s.exhaustedAttemptsError(err)
				}
				lastErr = err
				var suspended *routegate.SuspendedError
				if errors.As(err, &suspended) {
					failures.record(target.ID, suspended.Refusal, s.now())
				} else {
					lastOtherErr = err
				}
				break
			}
			attemptCount++
			embedding, resolveErr := target.Embedding()
			if resolveErr != nil {
				abortErr := attempt.abort("unsupported_feature")
				return openaiapi.EmbeddingResponse{}, gatewayError("unsupported_feature", "embedding primitive is unavailable", 400, errors.Join(resolveErr, abortErr))
			}
			semanticResponse, providerErr := embedding.EmbedSemantic(ctx, provider.EmbedCall{RequestID: requestID, ProviderModel: target.ProviderModel, Request: canonical})
			response := openaiapi.EmbeddingResponse{}
			if providerErr == nil {
				response, err = openaiwire.RenderEmbeddingResult(semanticResponse)
				if err != nil {
					providerErr = &provider.Error{Class: provider.ErrorMalformed, Ambiguous: true, Message: "render canonical embedding result", Cause: err}
				}
			}
			settlement := embeddingSettlement(
				semanticResponse, providerErr, inputTokens, attempt.pricingTarget, attempt.accounting.ReservationMicrosUSD,
			)
			if providerErr == nil {
				if err := attempt.finishEmbedding(settlement); err != nil {
					return openaiapi.EmbeddingResponse{}, err
				}
				response.Model = request.Model
				return response, nil
			}
			if err := attempt.finish(providerErr, settlement); err != nil {
				return openaiapi.EmbeddingResponse{}, err
			}
			lastErr = providerErr
			upstream, rateLimited := definitiveRateLimit(providerErr, target)
			allDispatchesRateLimited = allDispatchesRateLimited && rateLimited
			if rateLimited {
				now := s.now()
				refusal := routegate.Refusal{Kind: routegate.RefusalRateLimited, RetryAfter: min(upstream.RetryAfter, routegate.MaxUpstreamRetryAfter)}
				if blocked, ok := s.routes.Blocked(target, now); ok && (upstream.RetryAfter > 0 || blocked.Kind != routegate.RefusalRateLimited) {
					refusal = blocked
				}
				failures.record(target.ID, refusal, now)
			} else {
				lastOtherErr = providerErr
				failures.record(target.ID, routegate.Refusal{}, time.Time{})
			}
			if !walkOn(providerErr, attempt) {
				if err := run.finalize("provider_error"); err != nil {
					return openaiapi.EmbeddingResponse{}, gatewayError(
						"accounting_unavailable", "request accounting could not be finalized", 503, err,
					)
				}
				return openaiapi.EmbeddingResponse{}, terminalProviderError(providerErr)
			}
		}
		if attemptCount >= s.maxAttempts || ctx.Err() != nil {
			break
		}
	}
	if err := run.finalize("provider_error"); err != nil {
		return openaiapi.EmbeddingResponse{}, gatewayError(
			"accounting_unavailable", "request accounting could not be finalized", 503, err,
		)
	}
	if ctx.Err() != nil {
		return openaiapi.EmbeddingResponse{}, ctx.Err()
	}
	if retryAfter, allRateLimited := failures.allRateLimited(configuredCount, s.now()); allRateLimited {
		if claim != nil && attemptCount > 0 && allDispatchesRateLimited {
			claim.retryableRefused = true
		}
		return openaiapi.EmbeddingResponse{}, upstreamRateLimitError(retryAfter)
	}
	var upstream *provider.Error
	if errors.Is(lastErr, routegate.ErrSuspended) || (errors.As(lastErr, &upstream) && upstream.Class == provider.ErrorRateLimit) {
		if lastOtherErr != nil {
			return openaiapi.EmbeddingResponse{}, s.exhaustedAttemptsError(lastOtherErr)
		}
		if refusal, ok := failures.otherSuspension(s.now()); ok {
			return openaiapi.EmbeddingResponse{}, suspendedAliasError(refusal)
		}
	}
	failure := s.exhaustedAttemptsError(lastErr)
	var mapped *Error
	if claim != nil && attemptCount > 0 && allDispatchesRateLimited &&
		errors.As(failure, &mapped) && mapped.Code == "provider_rate_limit" {
		claim.retryableRefused = true
	}
	return openaiapi.EmbeddingResponse{}, failure
}

func accumulateTPMTokens(total int64, settlement budget.Settlement) int64 {
	attempt := settlement.ProviderInputTokens + settlement.ProviderOutputTokens
	if attempt < 0 || total > math.MaxInt64-attempt {
		return math.MaxInt64
	}
	return total + attempt
}

func (s *Service) cleanup(attempt budget.Attempt, settlement budget.Settlement, outcome string) error {
	if err := s.settleAttempt(attempt, settlement); err != nil {
		return err
	}
	return s.finalizeRequest(attempt.Request(), outcome)
}

func (s *Service) settleAttempt(attempt budget.Attempt, settlement budget.Settlement) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	return s.accounting.Settle(ctx, attempt, settlement)
}

func (s *Service) finalizeRequest(request budget.Request, outcome string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	return s.accounting.Finalize(ctx, request, outcome)
}

func estimateReservation(inputTokens, outputTokens int64, target provider.Target) (int64, error) {
	tier := target.PriceTier()
	var reservation int64
	var err error
	if target.OrdinaryInputEstimate {
		var cost domain.PriceCostBreakdown
		cost, err = tier.Calculate(domain.BilledTokens{Input: inputTokens, Output: outputTokens})
		reservation = cost.TotalCostMicrosUSD
	} else {
		reservation, err = tier.ReservationCost(inputTokens, outputTokens)
	}
	if err != nil {
		return 0, gatewayError("accounting_error", "unable to estimate request cost", 503, err)
	}
	if reservation == 0 {
		reservation = 1
	}
	return reservation, nil
}

// walkOn decides whether the loop should try the next candidate after a failure.
//
// Retryable answers a different question — may this same call be re-issued —
// and it is an execution and billing judgement the adapter owns. Whether another
// upstream may be tried is not that question, and it was bound to Retryable only
// because, with nothing remembering a refusal, walking on after a 401 or a 402
// meant every subsequent request paid the same failed round trip to the same
// dead upstream. A suspension collapses that cost to once per window, so the
// binding can come off: a failure the gate has just taken a target out of
// service for is one the request may walk past.
//
// Ambiguous still stops the walk, unchanged. A 5xx that may already be billing
// must not be duplicated somewhere else, whatever else is known about it.
func walkOn(providerErr error, attempt *activeAttempt) bool {
	if errors.Is(providerErr, redaction.ErrPolicyRejected) {
		return false
	}
	var writeErr downstreamWriteError
	if errors.As(providerErr, &writeErr) {
		return false
	}
	if attempt != nil && attempt.projectDeadlineExceeded {
		return false
	}
	if retryable(providerErr) {
		return true
	}
	if attempt == nil || !attempt.suspendedScope {
		return false
	}
	var classified *provider.Error
	if errors.As(providerErr, &classified) && classified.Ambiguous {
		return false
	}
	return true
}

func retryable(err error) bool {
	var classified *provider.Error
	if !errors.As(err, &classified) {
		return false
	}
	if classified.Ambiguous {
		return false
	}
	return classified.Retryable ||
		classified.Class == provider.ErrorMalformed ||
		classified.Class == provider.ErrorProvider5xx
}

func (s *Service) waitRetry(ctx context.Context, retryIndex int, previous error) error {
	delay := s.retryBaseDelay
	for index := 0; index < retryIndex && delay < s.retryMaxDelay; index++ {
		if delay > s.retryMaxDelay/2 {
			delay = s.retryMaxDelay
			break
		}
		delay *= 2
	}
	if delay > s.retryMaxDelay {
		delay = s.retryMaxDelay
	}
	if s.retryJitter {
		var random [1]byte
		if _, err := cryptorand.Read(random[:]); err == nil {
			delay = delay/2 + time.Duration(int64(delay/2)*int64(random[0])/255)
		}
	}
	var classified *provider.Error
	if errors.As(previous, &classified) && classified.RetryAfter > delay {
		delay = min(classified.RetryAfter, s.retryMaxDelay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *Service) admitTokenGuard(
	ctx context.Context,
	principal auth.AuthResult,
	targets []provider.Target,
	totalTokens, inputTokens, outputTokens int64,
) (*tokenguard.Lease, string, error) {
	selectedAt := s.now().UTC()
	maximumCost, pricingViewDigest, err := s.captureTokenGuardPricingView(ctx, principal, targets, inputTokens, outputTokens, selectedAt)
	if err != nil {
		return nil, "", err
	}
	input := tokenguard.Input{
		PolicyID:               principal.Project.TokenGuardPolicyID,
		ProjectID:              principal.Project.ID,
		KeyID:                  principal.Key.ID,
		EstimatedTokens:        totalTokens,
		EstimatedCostMicrosUSD: maximumCost,
		Now:                    s.now(),
	}
	if source, ok := requestmeta.SourceIP(ctx); ok {
		mac := hmac.New(sha256.New, s.sourceHashKey[:])
		_, _ = mac.Write(source.AsSlice())
		copy(input.SourceHash[:], mac.Sum(nil))
		input.HasSource = true
	}
	decision, lease := s.tokenGuard.Acquire(input)
	if !decision.Allowed {
		s.rejections.tokenGuard.Add(1)
		return nil, "", gatewayError(
			"token_guard_blocked",
			"gateway key is temporarily blocked due to anomalous token usage",
			403,
			nil,
		)
	}
	return lease, pricingViewDigest, nil
}

type tokenGuardPriceViewEntry struct {
	TargetID       string `json:"target_id"`
	DeploymentID   string `json:"deployment_id,omitempty"`
	EvidenceStatus string `json:"evidence_status"`
	SnapshotSHA256 string `json:"snapshot_sha256,omitempty"`
	LegacyCost     *int64 `json:"legacy_cost_micros_usd,omitempty"`
}

func (s *Service) captureTokenGuardPricingView(
	ctx context.Context,
	principal auth.AuthResult,
	targets []provider.Target,
	inputTokens, outputTokens int64,
	selectedAt time.Time,
) (int64, string, error) {
	entries := make([]tokenGuardPriceViewEntry, 0, len(targets))
	var maximumCost int64
	for _, target := range targets {
		entry := tokenGuardPriceViewEntry{TargetID: target.ID, DeploymentID: target.DeploymentID}
		if s.pricing != nil && target.DeploymentID != "" {
			price, err := s.pricing.SelectDeploymentPriceVersion(ctx, target.DeploymentID, selectedAt)
			if errors.Is(err, domain.ErrPriceUnavailable) {
				entry.EvidenceStatus = string(domain.PriceEvidenceUnknown)
				entries = append(entries, entry)
				if _, policyErr := s.unknownPricePolicyEvidence(principal); policyErr != nil {
					return 0, "", policyErr
				}
				continue
			}
			if err != nil {
				return 0, "", gatewayError("price_unavailable", "candidate pricing could not be selected", http.StatusConflict, err)
			}
			snapshot, err := domain.NewVersionedPriceSnapshot(price, selectedAt)
			if err != nil {
				return 0, "", gatewayError("accounting_error", "candidate pricing snapshot is invalid", http.StatusServiceUnavailable, err)
			}
			// Token Guard uses the same quote as attempt reservation.
			reservation, err := snapshotReservationCost(snapshot, target, inputTokens, outputTokens)
			if err != nil {
				return 0, "", gatewayError("accounting_error", "candidate cost could not be calculated", http.StatusServiceUnavailable, err)
			}
			digest, err := snapshot.Digest()
			if err != nil {
				return 0, "", err
			}
			entry.EvidenceStatus, entry.SnapshotSHA256 = string(domain.PriceEvidenceVersioned), digest
			entries = append(entries, entry)
			if reservation > maximumCost {
				maximumCost = reservation
			}
			continue
		}
		cost, err := estimateReservation(inputTokens, outputTokens, target)
		if err != nil {
			return 0, "", err
		}
		entry.EvidenceStatus, entry.LegacyCost = "legacy_unversioned", &cost
		entries = append(entries, entry)
		if cost > maximumCost {
			maximumCost = cost
		}
	}
	payload := struct {
		PricingSelectedAt time.Time                  `json:"pricing_selected_at"`
		Entries           []tokenGuardPriceViewEntry `json:"entries"`
	}{PricingSelectedAt: selectedAt, Entries: entries}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return 0, "", err
	}
	digest := sha256.Sum256(encoded)
	return maximumCost, fmt.Sprintf("sha256:%x", digest[:]), nil
}

func (s *Service) unknownPricePolicyEvidence(principal auth.AuthResult) (*domain.UnknownPricePolicyEvidence, error) {
	if s.pricingUnknownPolicy != "allow_without_cost_governance" || principal.Project.DailyBudgetMicrosUSD != 0 ||
		s.tokenGuard.HasCostDimension(principal.Project.TokenGuardPolicyID) {
		return nil, gatewayError("price_unavailable", "known pricing is required by instance or project cost governance", http.StatusConflict, domain.ErrPriceUnavailable)
	}
	status := "none"
	if principal.Project.TokenGuardPolicyID != "" {
		status = "non_cost_dimensions_only"
	}
	evidence := &domain.UnknownPricePolicyEvidence{
		PolicyVersion: "pricing-unknown-policy-v1", ProjectID: principal.Project.ID,
		TokenGuardStatus: status, ReasonCode: "cost_governance_disabled",
		InstanceExplicitOptIn: true, CostGovernanceDisabled: true,
	}
	return evidence, evidence.Validate()
}

// unservableError names what a route could not serve. The filters compute every
// reason and used to discard all of them, which left a refusal that says a
// request was turned away without saying what about it — the operator's next
// move is a bisect of a body they may not have written.
//
// The names are safe to return because none of them is caller data: capability
// keys are the same vocabulary the console shows, and the field names are the
// ones docs/compatibility/endpoint-manifests.json already publishes.
func (s *Service) unservableError(message string, reasons []string) *Error {
	s.rejections.routeCapability.Add(1)
	if len(reasons) > 0 {
		message += ": " + strings.Join(reasons, ", ")
	}
	return gatewayError("unsupported_feature", message, 400, nil)
}

// unservableReasons collects, across every candidate the route offered, the
// capability each one lacked, the request member its profile cannot carry, and
// the operation it does not implement. Every candidate is reported because every
// candidate was dropped: naming only the first would send an operator to fix one
// deployment while the rest of the route fails for other reasons.
func unservableReasons(candidates []provider.Target, request semantic.GenerateRequest, operation provider.Operation) []string {
	reasons := newReasonSet()
	for _, target := range candidates {
		reasons.addAll(missingCapabilities([]provider.Target{target}, request.Requirements))
		reasons.addAll(compatibility.UnsupportedGenerateFieldsForTarget(target.ProfileID, target.CapabilityModel(), request))
		if targetReasoningIsUnrenderable(target, request) {
			// Not a capability key and not a request field, because it is neither:
			// the request asked for nothing and the target is not lacking
			// anything. It is safe to return for the same reason the others are —
			// it names a property of the deployment and the endpoint, never
			// caller data.
			reasons.add("target_reasons_unasked")
		}
		if _, ok := target.ResolveOperation(operation); !ok {
			reasons.add(string(operation))
		}
	}
	return reasons.values
}

func missingCapabilities(candidates []provider.Target, requirements semantic.Requirements) []string {
	reasons := newReasonSet()
	for _, target := range candidates {
		// Table order, not map order: a refusal that lists its reasons
		// differently each time is a refusal an operator cannot diff.
		for _, pairing := range capabilityRequirements {
			if pairing.required(requirements) && !pairing.served(target.Capabilities) {
				reasons.add(pairing.name)
			}
		}
	}
	return reasons.values
}

type reasonSet struct {
	seen   map[string]struct{}
	values []string
}

func newReasonSet() *reasonSet { return &reasonSet{seen: map[string]struct{}{}} }

func (r *reasonSet) add(value string) {
	if _, exists := r.seen[value]; exists || value == "" {
		return
	}
	r.seen[value] = struct{}{}
	r.values = append(r.values, value)
}

func (r *reasonSet) addAll(values []string) {
	for _, value := range values {
		r.add(value)
	}
}

// capabilityRequirements pairs what a request needs with the capability that
// serves it, under the name the console and the model catalogue already use.
//
// It is one table because it used to be two: the filter matched requirement to
// capability in a boolean expression, and the refusal that names what a route
// could not serve rebuilt the same pairing in its own list. Two copies of a
// mapping is a mapping that drifts, and the drift is silent — a requirement
// paired in one place and forgotten in the other either refuses without saying
// why or does not refuse at all.
//
// The two sides also used to be spelled differently, requirement InputImage
// against capability vision and StructuredJSON against json_mode, so the table
// was the only place the reader could learn they were the same thing. They share
// the dictionary's names now, and TestEveryCapabilityShapedRequirementIsPaired
// holds a new one to being either paired here or listed as deliberately not.
var capabilityRequirements = []struct {
	name     string
	required func(semantic.Requirements) bool
	served   func(provider.Capabilities) bool
}{
	{"tools", func(r semantic.Requirements) bool { return r.Tools }, func(c provider.Capabilities) bool { return c.Tools }},
	{"vision", func(r semantic.Requirements) bool { return r.Vision }, func(c provider.Capabilities) bool { return c.Vision }},
	{"fetched_image", func(r semantic.Requirements) bool { return r.FetchedImage }, func(c provider.Capabilities) bool { return c.FetchedImage }},
	{"json_object", func(r semantic.Requirements) bool { return r.JSONObject }, func(c provider.Capabilities) bool { return c.JSONObject }},
	{"structured_outputs", func(r semantic.Requirements) bool { return r.StructuredOutputs }, func(c provider.Capabilities) bool { return c.StructuredOutputs }},
	{"developer_role", func(r semantic.Requirements) bool { return r.DeveloperRole }, func(c provider.Capabilities) bool { return c.DeveloperRole }},
	{"reasoning", func(r semantic.Requirements) bool { return r.Reasoning }, func(c provider.Capabilities) bool { return c.Reasoning }},
	{"stream_usage", func(r semantic.Requirements) bool { return r.StreamUsage }, func(c provider.Capabilities) bool { return c.StreamUsage }},
	{"provider_executed_tools", func(r semantic.Requirements) bool { return r.ProviderExecutedTools }, func(c provider.Capabilities) bool { return c.ProviderExecutedTools }},
}

func filterSemanticCapabilities(targets []provider.Target, requirements semantic.Requirements) []provider.Target {
	return slices.DeleteFunc(slices.Clone(targets), func(target provider.Target) bool {
		for _, pairing := range capabilityRequirements {
			if pairing.required(requirements) && !pairing.served(target.Capabilities) {
				return true
			}
		}
		return false
	})
}

func filterGenerateProfileCompatibility(targets []provider.Target, request semantic.GenerateRequest) []provider.Target {
	return slices.DeleteFunc(slices.Clone(targets), func(target provider.Target) bool {
		return len(compatibility.UnsupportedGenerateFieldsForTarget(target.ProfileID, target.CapabilityModel(), request)) > 0
	})
}

// filterUnrenderableReasoning drops a target that reasons whether or not the
// request asked, on an endpoint that cannot return what it produces.
//
// It is the only filter here keyed on something the request does not contain.
// The others ask whether a target can serve what was asked for; this one asks
// what arrives anyway. That distinction is the whole reason it exists: both
// production incidents this repository has had were requests that asked for
// nothing unusual, succeeded upstream, and could not be rendered back — the
// caller paid for reasoning they had no way to request and received a 502.
//
// Routing away is the mild outcome and it happens before the reservation. Where
// a route has another deployment the request is simply served by it; where it
// does not, the caller is told which capability the route could not meet instead
// of being charged for an answer they never see.
func filterUnrenderableReasoning(targets []provider.Target, request semantic.GenerateRequest) []provider.Target {
	return slices.DeleteFunc(slices.Clone(targets), func(target provider.Target) bool {
		return targetReasoningIsUnrenderable(target, request)
	})
}

func targetReasoningIsUnrenderable(target provider.Target, request semantic.GenerateRequest) bool {
	return target.ReasonsUnasked && !compatibility.ReasoningAnswerSurvives(
		compatibility.NorthboundProfileID(request.Source.ProfileID), target.ProfileID)
}

func filterEmbeddingProfileCompatibility(targets []provider.Target, request semantic.EmbeddingRequest) []provider.Target {
	return slices.DeleteFunc(slices.Clone(targets), func(target provider.Target) bool {
		return len(compatibility.UnsupportedEmbeddingFields(target.ProfileID, request)) > 0
	})
}

func filterPrimitiveTargets(targets []provider.Target, operation provider.Operation) []provider.Target {
	return slices.DeleteFunc(slices.Clone(targets), func(target provider.Target) bool {
		_, ok := target.ResolveOperation(operation)
		return !ok
	})
}

func filterTokenCapabilities(targets []provider.Target, inputTokens, outputTokens int64) []provider.Target {
	return slices.DeleteFunc(slices.Clone(targets), func(target provider.Target) bool {
		capabilities := target.Capabilities
		if capabilities.MaxOutputTokens > 0 && outputTokens > capabilities.MaxOutputTokens {
			return true
		}
		if capabilities.MaxContextTokens > 0 {
			total, err := addTokens(inputTokens, outputTokens)
			return err != nil || total > capabilities.MaxContextTokens
		}
		return false
	})
}

func requestUsesVision(request openaiapi.ChatCompletionRequest) bool {
	for _, message := range request.Messages {
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(message.Content, &parts) != nil {
			continue
		}
		for _, part := range parts {
			switch part.Type {
			case "image", "image_url", "input_image":
				return true
			}
		}
	}
	return false
}

func authorizeSource(ctx context.Context, project domain.Project) error {
	if len(project.AllowedCIDRs) == 0 {
		return nil
	}
	source, ok := requestmeta.SourceIP(ctx)
	if !ok {
		return gatewayError("source_not_allowed", "request source is not allowed for this project", 403, nil)
	}
	for _, prefix := range project.AllowedCIDRs {
		if prefix.Contains(source) {
			return nil
		}
	}
	return gatewayError("source_not_allowed", "request source is not allowed for this project", 403, nil)
}

// ambiguousProviderFailure reports a failure the provider may still have
// executed. It is the single test that decides whether a failed attempt owes
// anything: a definitive failure commits nothing, an ambiguous one is settled
// on the reservation because the work may have been done — and billed —
// upstream. Every settlement path asks it, so none of them can drift into
// refunding a served attempt or charging for one that never ran.
func ambiguousProviderFailure(err error) bool {
	var classified *provider.Error
	return errors.As(err, &classified) && classified.Ambiguous
}

func settlementForResult(
	response semantic.GenerateResult,
	providerErr error,
	estimatedInputTokens int64,
	estimatedOutputTokens int64,
	target provider.Target,
	reservationMicrosUSD int64,
) budget.Settlement {
	prepared := domain.BilledTokens{Input: estimatedInputTokens, Output: estimatedOutputTokens}
	result := budget.Settlement{Outcome: "success"}
	if providerErr != nil {
		result.Outcome = "provider_error"
		if !ambiguousProviderFailure(providerErr) {
			return result
		}
	}
	if validSemanticUsage(response.Usage) {
		recordGenerationUsage(&result, *response.Usage, target, prepared)
	} else {
		result.ProviderInputTokens = estimatedInputTokens
		result.ProviderOutputTokens = estimatedOutputTokens
		result.PreparedOutputTokens = estimatedOutputTokens
		result.TokenEstimated, result.CostEstimated = true, true
	}
	setSettlementCost(&result, target, reservationMicrosUSD, prepared)
	return result
}

// usageEstimate returns only the missing part. A reported total constrains
// the split even when neither side was named. Preserve any reported subsets
// and use the local prompt estimate, bounded by the possible output, to
// divide the remainder. Never add a local estimate on top of that total.
func usageEstimate(u semantic.Usage, bound domain.BilledTokens) (input, output int64) {
	if u.TotalTokens > u.InputTokens+u.OutputTokens {
		remaining := u.TotalTokens - u.InputTokens - u.OutputTokens
		output = min(remaining, max(0, bound.Output-u.OutputTokens), max(0, u.TotalTokens-u.OutputTokens-bound.Input))
		return remaining - output, output
	}
	if u.InputIncomplete {
		input = max(0, bound.Input-u.InputTokens)
	}
	if u.OutputIncomplete {
		output = max(0, bound.Output-u.OutputTokens)
	}
	return input, output
}

// nativeAnthropicUsage translates a Messages usage block into the semantic
// convention, which the native path has to do for itself because nothing
// translates its payload.
//
// Anthropic reports input_tokens net of both cache tiers. Copying that field
// straight across under-reports the prompt by whatever the cache served — most
// of it on an agent workload — and leaves the tiers empty, so the cache-read
// rate never applies and the ledger records a prompt that never existed. The
// compatibility mapping already recovers the full span this way; the native path
// was reading the same field with the other meaning.
func nativeAnthropicUsage(usage anthropicapi.Usage) semantic.Usage {
	return anthropicwire.DecodeUsage(usage)
}

// Keep token evidence independent of the confidence in the rate or lifetime mix.
func recordGenerationUsage(result *budget.Settlement, usage semantic.Usage, target provider.Target, bound domain.BilledTokens) {
	input, output := usageEstimate(usage, bound)
	result.ProviderInputTokens = usage.InputTokens + input
	result.ProviderOutputTokens = usage.OutputTokens + output
	if usage.InputIncomplete && usage.OutputIncomplete && usage.InputTokens == 0 && usage.OutputTokens == 0 {
		result.TokenEstimated = true
		result.PreparedOutputTokens = result.ProviderOutputTokens
	} else {
		result.EstimatedInputTokens, result.EstimatedOutputTokens = input, output
	}
	result.ProviderCachedInputTokens = usage.CachedInputTokens
	result.ProviderCacheWriteInputTokens = usage.CacheWriteInputTokens
	result.ProviderCacheWriteLongInputTokens = usage.CacheWriteLongInputTokens
	result.ProviderReasoningTokens = usage.ReasoningTokens
	result.CostEstimated = usage.Inconsistent || input > 0 || output > 0 || usage.InputIncomplete || usage.OutputIncomplete || target.PriceTier().CacheWriteCostEstimated(domain.BilledTokens{
		CacheWrite: usage.CacheWriteInputTokens, CacheWriteLong: usage.CacheWriteLongInputTokens,
	}, usage.CacheWriteTTLPair != "")
}

// setSettlementCost bills the attempt at its pinned rates. An estimated
// generation prompt uses the conservative split, while synthetic resource
// units use ordinary input. Settlement stores the split for Ledger validation.
func setSettlementCost(result *budget.Settlement, target provider.Target, reservationMicrosUSD int64, prepared domain.BilledTokens) {
	tier := target.PriceTier()
	if tier.Provenance != nil && tier.Provenance.Source == domain.PriceTierZoneUnavailable {
		result.CostEstimated = true
	}
	tokens := domain.BilledTokens{
		Input:          result.ProviderInputTokens,
		CachedInput:    result.ProviderCachedInputTokens,
		CacheWrite:     result.ProviderCacheWriteInputTokens,
		CacheWriteLong: result.ProviderCacheWriteLongInputTokens,
		Output:         result.ProviderOutputTokens,
	}
	if !target.OrdinaryInputEstimate {
		if result.TokenEstimated {
			tokens = tier.ConservativeTokens(tokens.Input, tokens.Output)
		} else if result.EstimatedInputTokens > 0 {
			// Only the missing span is uncertain. Keep all observed tiers.
			extra := tier.ConservativeTokens(result.EstimatedInputTokens, 0)
			tokens.CachedInput += extra.CachedInput
			tokens.CacheWrite += extra.CacheWrite
			tokens.CacheWriteLong += extra.CacheWriteLong
		}
	}
	cost, err := tier.Calculate(tokens)
	if err != nil {
		// Provider-reported usage can cost more than fits in micro-USD.
		// Settle with the prepared estimate and the matching token split so
		// recovery and the Ledger can reproduce the same charge.
		tokens = prepared
		if !target.OrdinaryInputEstimate {
			tokens = tier.ConservativeTokens(prepared.Input, prepared.Output)
		}
		result.PreparedOutputTokens = prepared.Output
		result.ProviderReasoningTokens = 0
		result.EstimatedInputTokens, result.EstimatedOutputTokens = 0, 0
		result.TokenEstimated, result.CostEstimated = true, true
		cost, err = tier.Calculate(tokens)
	}
	result.ProviderInputTokens = tokens.Input
	result.ProviderOutputTokens = tokens.Output
	result.ProviderCachedInputTokens = tokens.CachedInput
	result.ProviderCacheWriteInputTokens = tokens.CacheWrite
	result.ProviderCacheWriteLongInputTokens = tokens.CacheWriteLong
	if err != nil {
		result.CommittedMicrosUSD = reservationMicrosUSD
		return
	}
	result.CommittedMicrosUSD = cost.TotalCostMicrosUSD
}

// enrichSettlement records on the settlement what the failure was, so the
// ledger's account of an attempt and the log's agree.
//
// The classification comes from describeProviderFailure rather than being
// repeated here. It was repeated here, and the two copies had already drifted:
// this one mapped a cancellation to `canceled` while the log wrote a literal
// `client_disconnected_or_timed_out`, so one attempt produced two different
// answers to "what class of failure was this" depending on which record you
// read.
func enrichSettlement(result *budget.Settlement, providerErr error, target provider.Target, startedAt, completedAt time.Time) {
	if completedAt.After(startedAt) {
		result.LatencyMillis = completedAt.Sub(startedAt).Milliseconds()
	}
	if providerErr == nil {
		if result.Outcome == outcomeSuccess {
			result.HTTPStatus = http.StatusOK
			return
		}
		// The upstream answered and this side refused the answer — a redaction
		// policy, or a rewrite that could not be represented. Recording 200
		// here was wrong twice over: the console rendered a red dot beside
		// "HTTP 200", and a blank phase made a record written today look like
		// one written before the field existed.
		result.FailurePhase = phaseResponseRender
		return
	}
	// The target is not needed for the fields the settlement keeps — it already
	// carries route, deployment and provider of its own — so this asks only for
	// the classification.
	descriptor := describeProviderFailure(providerErr, target)
	result.ErrorClass = string(descriptor.Class)
	result.HTTPStatus = descriptor.ProviderStatus
	result.ProviderCode = descriptor.ProviderCode
	result.ProviderFailureReason = descriptor.ProviderFailureReason
	result.ProviderRequestID = descriptor.ProviderRequestID
	result.FailurePhase = descriptor.Phase
	result.Retryable = descriptor.Retryable
	result.Ambiguous = descriptor.Ambiguous
	result.FailureSemanticsRecorded = descriptor.FailureSemanticsRecorded
}

func embeddingSettlement(
	response semantic.EmbeddingResult,
	providerErr error,
	estimatedInputTokens int64,
	target provider.Target,
	reservationMicrosUSD int64,
) budget.Settlement {
	prepared := domain.BilledTokens{Input: estimatedInputTokens}
	result := budget.Settlement{Outcome: "success"}
	if providerErr != nil {
		result.Outcome = "provider_error"
		if !ambiguousProviderFailure(providerErr) {
			return result
		}
	}
	// Embeddings have no output side. A total alone describes the whole input.
	if u := response.Usage; u != nil && u.Source == semantic.UsageLocallyEstimated && u.Validate() == nil && u.InputTokens > 0 && u.InputTokens <= maxAccountableTokens {
		result.ProviderInputTokens = u.InputTokens
		result.TokenEstimated, result.CostEstimated = true, true
	} else if validSemanticUsage(u) && (!u.InputIncomplete || u.TotalTokens > 0) {
		result.ProviderInputTokens = u.InputTokens
		if u.InputIncomplete {
			result.ProviderInputTokens = u.TotalTokens
		}
	} else {
		result.ProviderInputTokens = estimatedInputTokens
		result.TokenEstimated, result.CostEstimated = true, true
	}
	setSettlementCost(&result, target, reservationMicrosUSD, prepared)
	return result
}

func streamSettlement(
	usage *semantic.Usage,
	providerErr error,
	emitted bool,
	estimatedInputTokens int64,
	estimatedOutputTokens int64,
	deliveredOutputTokens int64,
	target provider.Target,
	reservationMicrosUSD int64,
) budget.Settlement {
	prepared := domain.BilledTokens{Input: estimatedInputTokens, Output: estimatedOutputTokens}
	result := budget.Settlement{Outcome: "success"}
	if providerErr != nil {
		result.Outcome = "provider_error"
	}
	if validSemanticUsage(usage) {
		bound := prepared
		if providerErr == nil || emitted || deliveredOutputTokens > 0 {
			bound.Output = min(estimatedOutputTokens, max(1, deliveredOutputTokens))
		}
		recordGenerationUsage(&result, *usage, target, bound)
	} else if providerErr == nil || emitted {
		estimate := cappedOutputEstimate(estimatedOutputTokens, max(1, deliveredOutputTokens))
		result.ProviderInputTokens = estimatedInputTokens
		result.ProviderOutputTokens = estimate
		result.PreparedOutputTokens = estimate
		result.TokenEstimated = true
		result.CostEstimated = true
	} else {
		if !ambiguousProviderFailure(providerErr) {
			// A definitive failure with nothing delivered and no usage means
			// the provider never served this attempt, so there is no cost to
			// commit — not even the fixed per-request fee, which pays for a
			// request the provider actually received. This mirrors how
			// settlementForResult treats the same outcome.
			return result
		}
		// Nothing was delivered, so there is nothing to bound the estimate
		// with: an ambiguous failure means the request may have been served
		// in full upstream, and that is what the reservation covers.
		result.ProviderInputTokens = estimatedInputTokens
		result.ProviderOutputTokens = estimatedOutputTokens
		result.PreparedOutputTokens = estimatedOutputTokens
		result.TokenEstimated = true
		result.CostEstimated = true
	}
	setSettlementCost(&result, target, reservationMicrosUSD, prepared)
	return result
}

// deliveredChunkBytes measures what the provider generated into a chunk, which
// is the only bound the gateway holds on an attempt whose usage never arrived.
//
// Tool-call arguments and reasoning text count: they are generated tokens the
// upstream bills for, and a tool-forced turn can be made entirely of them. While
// only Delta.Content counted, a stream that delivered nothing else measured zero
// bytes, the estimate was capped at the one-token floor, and the ledger recorded
// a token against thousands the operator was charged — a shortfall any caller
// could repeat by dropping the connection before the usage frame.
//
// A tool call's identity is not counted: the stream redactor re-sends the merged
// call metadata with every fragment, so its name and id would be added once per
// chunk for a value the provider generated once.
func deliveredChunkBytes(chunk openaiapi.ChatCompletionResponse) int64 {
	total := int64(0)
	for _, choice := range chunk.Choices {
		if choice.Delta == nil {
			continue
		}
		if text, ok := openaiapi.DecodeTextContent(choice.Delta.Content); ok {
			total += int64(len(text))
		} else {
			total += int64(len(choice.Delta.Content))
		}
		total += int64(len(choice.Delta.ReasoningContent))
		for _, call := range choice.Delta.ToolCalls {
			total += int64(len(call.Function.Arguments))
		}
	}
	return total
}

// cappedOutputEstimate bounds an output estimate by what the gateway actually
// wrote to the caller. Without max_tokens the estimate is the project's output
// ceiling, which can be tens of thousands of tokens, so a stream that delivered
// twenty and then broke was billed for the ceiling. The delivered byte count is
// a real upper bound on what the provider produced for this request, and the
// gateway is the one holding it.
func cappedOutputEstimate(estimated, delivered int64) int64 {
	if delivered > 0 && delivered < estimated {
		return delivered
	}
	return estimated
}

func validSemanticUsage(usage *semantic.Usage) bool {
	if usage == nil || usage.Source != semantic.UsageProviderReported || usage.Validate() != nil {
		return false
	}
	if usage.InputIncomplete && usage.OutputIncomplete && usage.TotalTokens == 0 {
		return false
	}
	if usage.InputTokens > maxAccountableTokens ||
		usage.OutputTokens > maxAccountableTokens ||
		usage.TotalTokens > maxAccountableTokens {
		return false
	}
	return true
}

// resolveOutputLimit binds the Project's per-candidate ceiling to the dispatch
// copy before profile selection. The idempotency fingerprint keeps the original
// request. Profiles unable to bound the whole completion (including reasoning)
// can then be excluded by their existing field rules.
// With no caller or Project limit, 1024 remains a reservation estimate only.
func resolveOutputLimit(request *semantic.GenerateRequest, projectLimit int64) (int64, error) {
	requested := defaultMaximumOutputTokens
	switch {
	case request.CompletionTokenLimit != nil:
		requested = *request.CompletionTokenLimit
	case request.VisibleOutputTokenLimit != nil:
		requested = *request.VisibleOutputTokenLimit
	case projectLimit > 0:
		requested = projectLimit
		request.CompletionTokenLimit = new(projectLimit)
	}
	if projectLimit > 0 && requested > projectLimit {
		return 0, gatewayError("token_limit_exceeded", "requested output tokens exceed the project limit", 400, nil)
	}
	// Context and output limits are per candidate. Spend, TPM and the
	// fallback estimate cover all generated candidates.
	count := candidateCount(*request)
	if requested <= 0 || count <= 0 || requested > maxAccountableTokens/count {
		return 0, gatewayError("token_limit_exceeded", "requested token count is too large", 400, nil)
	}
	return requested * count, nil
}

func candidateCount(r semantic.GenerateRequest) int64 {
	if r.Candidates == nil {
		return 1
	}
	return int64(*r.Candidates)
}

func estimateOutputFromBytes(bytes int64) int64 {
	return (bytes + 3) / 4
}

func estimateInputTokens(bytes int64) int64 {
	if bytes <= 0 {
		return 1
	}
	return (bytes + 3) / 4
}

// estimateGenerateInputTokens is estimateInputTokens for a request that may carry
// images. The wire bytes include each image's URL — a data URL is the whole
// picture in base64 — and counting that as text is how a 400 KB photograph became
// a six-figure token estimate. Take those bytes back out and charge each image the
// ceiling in semantic instead.
func estimateGenerateInputTokens(bytes int64, request semantic.GenerateRequest) int64 {
	images := int64(0)
	for _, message := range request.Messages {
		for _, part := range message.Content {
			if part.Kind != semantic.ContentInputImage {
				continue
			}
			images++
			bytes -= int64(len(part.URL))
		}
	}
	if images == 0 {
		return estimateInputTokens(bytes)
	}
	return estimateInputTokens(bytes) + images*semantic.ImageInputTokenCeiling
}

// redactionPreservedRequirements refuses a request whose redaction changed what
// it asks of a target.
//
// Capability filtering runs before redaction, on the requirements the caller's
// request derived. Redaction rewrites text, tool arguments and the address an
// image is named by — and that last one can move a requirement: masking inside
// a data URL turns bytes the request carried into an address somebody has to go
// and get, which is fetched_image, which the chosen target may not have.
//
// Re-filtering afterwards would be the other answer, and it is the wrong one:
// the caller would silently be served by a different deployment than the one
// their request selected, at a different price. Refusing says what happened.
//
// The previous arrangement re-derived the requirements by decoding the redacted
// Chat request again, and then used them without comparing — so this case
// routed on one set of requirements and executed under another.
func redactionPreservedRequirements(request semantic.GenerateRequest) error {
	derived := request.DeriveRequirements()
	if derived != request.Requirements {
		return errors.New("redaction changed the capabilities the request requires")
	}
	return nil
}

func addTokens(left, right int64) (int64, error) {
	if left < 0 || right < 0 || left > math.MaxInt64-right {
		return 0, errors.New("token count overflow")
	}
	return left + right, nil
}

func mapProviderError(err error) error {
	var classified *provider.Error
	if !errors.As(err, &classified) {
		return gatewayError("provider_error", "provider request failed", 502, nil)
	}
	var mapped *Error
	switch classified.Class {
	case provider.ErrorBadRequest:
		mapped = gatewayError("invalid_request_error", "provider rejected the request", 400, nil)
	case provider.ErrorAuthentication:
		mapped = gatewayError("provider_authentication_error", "provider authentication failed", 502, nil)
	case provider.ErrorRateLimit:
		mapped = gatewayError("provider_rate_limit", "provider rate limit exceeded", 429, nil)
	case provider.ErrorTimeout:
		mapped = gatewayError("provider_timeout", "provider timed out", 504, nil)
	default:
		mapped = gatewayError("provider_error", "provider request failed", 502, nil)
	}
	// A Provider error's message and cause are upstream-controlled and may quote
	// the credential the authorizer presented. The gateway preserves the safe
	// classification above, but never exposes that error through Unwrap: HTTP is
	// not the only consumer of Service, and an embedder logging `%+v` deserves
	// the same credential boundary as gatewayapi.
	// Bounded as the route gate bounds it: a caller told to wait a day by one
	// bad header is the same outage the gate's cap exists to prevent.
	mapped.RetryAfter = min(classified.RetryAfter, routegate.MaxUpstreamRetryAfter)
	// The upstream's own identifier does not travel to the caller: it is the
	// provider's vocabulary, and an application reading `anthropic_error` off a
	// public model alias learns who is behind it. The parameter joined to it is
	// the caller's own field, and without it "provider rejected the request" is
	// a refusal they can only act on by bisecting a payload they wrote.
	mapped.Param = provider.RefusalParameter(classified.ProviderCode)
	// The upstream's own identifier does not travel to the caller: it is the
	// provider's vocabulary, and an application reading `anthropic_error` off a
	// public model alias learns who is behind it. The parameter joined to it is
	// the caller's own field, and without it "provider rejected the request" is
	// a refusal they can only act on by bisecting a payload they wrote.
	return mapped
}

func (s *Service) mapLimitError(err error) error {
	mapped := gatewayError("policy_error", "request policy could not be evaluated", 503, err)
	switch {
	case errors.Is(err, limiter.ErrRPM):
		s.rejections.rpm.Add(1)
		mapped = gatewayError("rate_limit_exceeded", "project RPM limit exceeded", 429, err)
	case errors.Is(err, limiter.ErrTPMRequestTooLarge):
		s.rejections.tpm.Add(1)
		mapped = gatewayError("token_limit_exceeded", "estimated request tokens exceed the project TPM ceiling", 400, err)
	case errors.Is(err, limiter.ErrTPM):
		s.rejections.tpm.Add(1)
		mapped = gatewayError("token_rate_limit_exceeded", "project TPM limit exceeded", 429, err)
	case errors.Is(err, limiter.ErrConcurrency):
		s.rejections.projectConcurrency.Add(1)
		mapped = gatewayError("concurrency_limit_exceeded", "project concurrency limit exceeded", 429, err)
	}
	var limitErr *limiter.Error
	if errors.As(err, &limitErr) {
		mapped.RetryAfter = limitErr.RetryAfter
	}
	return mapped
}

func gatewayError(code, message string, status int, cause error) *Error {
	return &Error{Code: code, Message: message, HTTPStatus: status, Cause: cause}
}

// AccountingCapacityRetryAfter is what a caller refused because the
// accounting state is at its memory limit is told to wait: about as long as
// the requests already admitted take to settle and shrink it.
const AccountingCapacityRetryAfter = 5 * time.Second

func accountingCapacityExhausted(cause error) *Error {
	err := gatewayError("accounting_capacity_exhausted", "accounting state is at its memory limit; retry later", 503, cause)
	err.RetryAfter = AccountingCapacityRetryAfter
	return err
}

// returnFailure is gatewayError for the failures on the way back: the upstream
// answered, the attempt settled, and the answer could not be turned into the
// shape this surface returns.
//
// These are the only 502s the attempt log never sees — logProviderFailure runs
// where a provider error is recorded, and here there is no provider error. That
// left the operator with a 502 whose sentence names a stage and nothing else,
// and it is the failure most likely to be Halro's own: a termination, a content
// block or a usage shape one side of the translation cannot express.
//
// The cause is written because these sentences are Halro's, produced by its own
// decoders and renderers. No provider body reaches them.
func (s *Service) returnFailure(ctx context.Context, surface, message string, cause error) *Error {
	requestID, _ := requestmeta.RequestID(ctx)
	attributes := []any{"request_id", requestID, "surface", surface, "stage", message}
	if cause != nil {
		attributes = append(attributes, "reason", cause.Error())
	}
	s.logger.Warn("provider response could not be returned to the caller", attributes...)
	return gatewayError("provider_error", message, 502, cause)
}
