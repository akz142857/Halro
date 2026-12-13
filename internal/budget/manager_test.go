package budget

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/provider"
)

// testChainKey is a fixed 32-byte Ledger HMAC key for tests that append.
// Every event the ledger package writes is promoted to epoch 4 (ADR 0016),
// which requires a key to compute the frame MAC.
var testChainKey = bytes.Repeat([]byte{0x24}, 32)

func newTestManager(t testing.TB) (*Manager, *ledger.State, func()) {
	t.Helper()
	status := ledger.NewStatus()
	log, err := ledger.OpenWithOptions(filepath.Join(t.TempDir(), "usage.wal"), status, ledger.Options{ChainKey: testChainKey})
	if err != nil {
		t.Fatal(err)
	}
	state := ledger.NewState()
	manager, err := New(log, state, mustResolver(t, "UTC"))
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time {
		return time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	}
	return manager, state, func() { _ = log.Close() }
}

// settlementInLog reads an attempt's settlement back from the Ledger: the
// state keeps no settled attempts.
func settlementInLog(t testing.TB, log *ledger.Log, attemptID string) (ledger.Event, bool) {
	t.Helper()
	var found ledger.Event
	ok := false
	if _, err := log.Replay(ledger.Watermark{}, func(record ledger.Record) error {
		if record.Event.Kind == ledger.EventAttemptSettled && record.Event.AttemptID == attemptID {
			found, ok = record.Event, true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found, ok
}

func TestRequiredAccountingEventsWaitOnlyAfterLocalApply(t *testing.T) {
	state := ledger.NewState()
	var waited []uint64
	log, err := ledger.OpenWithOptions(filepath.Join(t.TempDir(), "usage.wal"), ledger.NewStatus(), ledger.Options{
		ChainKey: testChainKey, MaxBatch: 1,
		AfterDurable: func(batch ledger.DurableBatch) (uint64, error) {
			return batch.LastSequence, nil
		},
		WaitConfirmed: func(_ context.Context, index uint64) error {
			if state.Watermark().Sequence < index {
				t.Fatalf("confirmation wait for %d ran before local apply at %d", index, state.Watermark().Sequence)
			}
			waited = append(waited, index)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	manager, err := New(log, state, mustResolver(t, "UTC"))
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC) }
	request, err := manager.BeginRequest(context.Background(), "project_replication", "request_replication")
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := manager.ReserveLeaseDetailed(context.Background(), request, 100, LeaseSpec{
		Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: 10,
		PriceSnapshot:               testPriceSnapshot(t, domain.BillingModeMetered),
		TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, AttemptMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkStarted(context.Background(), attempt); err != nil {
		t.Fatal(err)
	}
	if err := manager.Settle(context.Background(), attempt, Settlement{CommittedMicrosUSD: 0, Outcome: "success"}); err != nil {
		t.Fatal(err)
	}
	if len(waited) != 2 || waited[0] != 2 || waited[1] != 3 {
		t.Fatalf("confirmation waits=%v, want reservation and attempt-start indexes [2 3]", waited)
	}
}

func TestReserveLeaseWaitConfirmedFailureReleasesLocalReservation(t *testing.T) {
	state := ledger.NewState()
	confirmErr := errors.New("replica disconnected")
	log, err := ledger.OpenWithOptions(filepath.Join(t.TempDir(), "usage.wal"), ledger.NewStatus(), ledger.Options{
		ChainKey: testChainKey, MaxBatch: 1,
		AfterDurable: func(batch ledger.DurableBatch) (uint64, error) {
			return batch.LastSequence, nil
		},
		WaitConfirmed: func(_ context.Context, _ uint64) error {
			return confirmErr
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	manager, err := New(log, state, mustResolver(t, "UTC"))
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC) }
	request, err := manager.BeginRequest(context.Background(), "project_ha_leak", "req_ha_leak")
	if err != nil {
		t.Fatal(err)
	}
	_, err = manager.ReserveLeaseDetailed(context.Background(), request, 100, LeaseSpec{
		Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: 80,
		PriceSnapshot:               testPriceSnapshot(t, domain.BillingModeMetered),
		TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, AttemptMetadata{})
	if !errors.Is(err, confirmErr) {
		t.Fatalf("expected confirmation error %v, got %v", confirmErr, err)
	}
	if pending := state.PendingReservations(); pending != 0 {
		t.Fatalf("local pending reservations leaked after WaitConfirmed failure: %d", pending)
	}
	balance := state.Balance(request.ProjectID, request.Period.ID, request.Period.TimezoneVersion)
	if balance.ReservedMicrosUSD != 0 || balance.CommittedMicrosUSD != 0 {
		t.Fatalf("budget balance leaked after WaitConfirmed failure: %#v", balance)
	}
}

func testPriceSnapshot(t testing.TB, mode domain.BillingMode) *domain.PriceSnapshot {
	t.Helper()
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	price := domain.DeploymentPriceVersion{
		ID: "price_test", DeploymentID: "dep_test", Version: 1, Revision: 1,
		BillingMode: mode, Currency: "USD", FormulaVersion: domain.PriceFormulaUSDTokensV1,
		EffectiveFrom: now.Add(-time.Hour), CreatedBy: "test", CreatedAt: now.Add(-time.Hour),
		Source: domain.PriceSource{Type: domain.PriceSourceManual, Assurance: domain.PriceAssuranceAsserted,
			ReceivedAt: now.Add(-time.Hour), ContentSHA256: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Reference: "test", AssertedWithoutArchive: true},
	}
	if mode == domain.BillingModeMetered {
		price.InputMicrosPerMillion, price.CachedInputMicrosPerMillion, price.OutputMicrosPerMillion = 1_000_000, 100_000, 2_000_000
	}
	snapshot, err := domain.NewVersionedPriceSnapshot(price, now)
	if err != nil {
		t.Fatal(err)
	}
	return &snapshot
}

func TestTypedFreeLeasePersistsLifecycleWithoutReservingMoney(t *testing.T) {
	manager, state, closeLog := newTestManager(t)
	defer closeLog()
	request, err := manager.BeginRequest(context.Background(), "project_free", "request_free")
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := manager.ReserveLeaseDetailed(context.Background(), request, 1, LeaseSpec{
		Mode: ledger.LeaseModeFree, PriceSnapshot: testPriceSnapshot(t, domain.BillingModeFree),
		PreparedInputTokens: 10, PreparedOutputTokens: 20,
		TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, AttemptMetadata{DeploymentID: "dep_test"})
	if err != nil {
		t.Fatal(err)
	}
	if state.PendingReservations() != 1 || state.Balance("project_free", request.Period.ID, request.Period.TimezoneVersion).ReservedMicrosUSD != 0 {
		t.Fatalf("free lease state is incorrect")
	}
	if err := manager.MarkStarted(context.Background(), attempt); err != nil {
		t.Fatal(err)
	}
	if err := manager.Settle(context.Background(), attempt, Settlement{ProviderInputTokens: 10, ProviderOutputTokens: 20, Outcome: "success"}); err != nil {
		t.Fatal(err)
	}
}

func TestResourceCompletionReleasesOpenRequest(t *testing.T) {
	manager, _, closeLog := newTestManager(t)
	defer closeLog()
	ctx := context.Background()
	request, err := manager.BeginRequest(ctx, "project_resource", "request_resource")
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := manager.ReserveLeaseDetailed(ctx, request, 100, LeaseSpec{
		Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: 10,
		PriceSnapshot:               testPriceSnapshot(t, domain.BillingModeMetered),
		TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, AttemptMetadata{ProviderResourceID: "resource_billing"})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkStarted(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	resource := domain.ProviderResource{ProjectID: request.ProjectID, ID: attempt.ProviderResourceID, AttemptID: attempt.AttemptID}
	if got := manager.openRequests.count(); got != 1 {
		t.Fatalf("open requests before job completion = %d, want 1", got)
	}
	if err := manager.SettleResource(ctx, resource, Settlement{Outcome: "success"}); err != nil {
		t.Fatal(err)
	}
	if got := manager.openRequests.count(); got != 0 {
		t.Fatalf("open requests after job completion = %d, want 0", got)
	}
}

func TestLeaseDeepCopiesSnapshotAndFixedOnlySettlementIsValidated(t *testing.T) {
	manager, _, closeLog := newTestManager(t)
	defer closeLog()
	snapshot := testPriceSnapshot(t, domain.BillingModeMetered)
	*snapshot.InputMicrosPerMillion, *snapshot.OutputMicrosPerMillion, *snapshot.FixedRequestMicrosUSD = 0, 0, 7
	request, err := manager.BeginRequest(context.Background(), "project_fixed", "request_fixed")
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := manager.ReserveLeaseDetailed(context.Background(), request, 100, LeaseSpec{Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: 7, PriceSnapshot: snapshot, TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, AttemptMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	*snapshot.FixedRequestMicrosUSD = 99
	if *attempt.PriceSnapshot.FixedRequestMicrosUSD != 7 {
		t.Fatal("lease snapshot aliased caller memory")
	}
	if err := manager.MarkStarted(context.Background(), attempt); err != nil {
		t.Fatal(err)
	}
	if err := manager.Settle(context.Background(), attempt, Settlement{CommittedMicrosUSD: 0, Outcome: "success"}); err == nil {
		t.Fatal("fixed-only zero-token settlement bypassed immutable formula")
	}
}

// The gateway settles a deterministic provider failure at zero tokens and zero
// cost, on the rule that a request the upstream did not serve owes nothing —
// the fixed per-request fee included. Re-deriving that fee from the snapshot and
// refusing the mismatch left the lease pending for the life of the process and
// handed the caller an accounting error in place of the provider's own, and the
// reservation was then charged in full by restart recovery.
func TestFailedAttemptSettlesAtZeroUnderFixedRequestFee(t *testing.T) {
	manager, state, closeLog := newTestManager(t)
	defer closeLog()
	snapshot := testPriceSnapshot(t, domain.BillingModeMetered)
	*snapshot.InputMicrosPerMillion, *snapshot.OutputMicrosPerMillion, *snapshot.FixedRequestMicrosUSD = 0, 0, 250
	request, err := manager.BeginRequest(context.Background(), "project_failed", "request_failed")
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := manager.ReserveLeaseDetailed(context.Background(), request, 10_000, LeaseSpec{
		Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: 250, PriceSnapshot: snapshot,
		PreparedInputTokens: 10, PreparedOutputTokens: 20,
		TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, AttemptMetadata{DeploymentID: "dep_test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkStarted(context.Background(), attempt); err != nil {
		t.Fatal(err)
	}
	if err := manager.Settle(context.Background(), attempt, Settlement{
		Outcome: "provider_error", ErrorClass: "bad_request", HTTPStatus: 400,
		FailurePhase: "provider", FailureSemanticsRecorded: true,
	}); err != nil {
		t.Fatalf("a failed attempt could not be settled: %v", err)
	}
	balance := state.Balance("project_failed", request.Period.ID, request.Period.TimezoneVersion)
	if balance.ReservedMicrosUSD != 0 || balance.CommittedMicrosUSD != 0 || state.PendingReservations() != 0 {
		t.Fatalf("the failed attempt did not release its reservation: %#v pending=%d",
			balance, state.PendingReservations())
	}
}

func TestRecoverStartedLeaseUsesFrozenPriceAndPreparedBounds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		legacy    bool
		feeExempt bool
		profile   domain.ProviderProfileID
		primitive provider.Primitive
		wantCost  int64
		wantLong  int64
	}{
		{name: "legacy snapshot", legacy: true, wantCost: 50},
		{name: "long write rate", wantCost: 70, wantLong: 10},
		{name: "waived pinned resource fee", profile: domain.ProfileOpenAIMediaResources, primitive: provider.PrimitiveOpenAIFiles, feeExempt: true, wantCost: 50},
		{name: "ordinary resource units", profile: domain.ProfileOpenAIMediaResources, primitive: provider.PrimitiveOpenAIFiles, wantCost: 50},
		{name: "ordinary embedding tokens", profile: domain.ProfileOpenAIChatEmbeddings, primitive: provider.PrimitiveOpenAIEmbeddings, wantCost: 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, state, closeLog := newTestManager(t)
			defer closeLog()
			request, err := manager.BeginRequest(context.Background(), "project_recovery", "request_recovery")
			if err != nil {
				t.Fatal(err)
			}
			snapshot := testPriceSnapshot(t, domain.BillingModeMetered)
			if tc.legacy {
				snapshot.CacheWriteMicrosPerMillion, snapshot.CacheWriteLongMicrosPerMillion = nil, nil
				*snapshot.CachedInputMicrosPerMillion = 5_000_000
			} else {
				*snapshot.CacheWriteLongMicrosPerMillion = 3_000_000
			}
			metadata := AttemptMetadata{DeploymentID: "dep_test", FixedFeeExempt: tc.feeExempt}
			if tc.feeExempt {
				*snapshot.FixedRequestMicrosUSD = 75
			}
			if tc.profile != "" {
				metadata.OfferingID = domain.OfferingOpenAIAPI
				metadata.ProfileID = tc.profile
				metadata.ProviderPrimitive = tc.primitive
			}
			attempt, err := manager.ReserveLeaseDetailed(context.Background(), request, 10_000, LeaseSpec{
				Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: tc.wantCost,
				PriceSnapshot: snapshot, PreparedInputTokens: 10, PreparedOutputTokens: 20,
				TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			}, metadata)
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.MarkStarted(context.Background(), attempt); err != nil {
				t.Fatal(err)
			}
			if err := manager.RecoverPendingLeases(context.Background()); err != nil {
				t.Fatal(err)
			}
			balance := state.Balance("project_recovery", request.Period.ID, request.Period.TimezoneVersion)
			if balance.ReservedMicrosUSD != 0 || balance.CommittedMicrosUSD != tc.wantCost || state.PendingReservations() != 0 {
				t.Fatalf("recovered balance=%#v pending=%d", balance, state.PendingReservations())
			}
			settled, ok := settlementInLog(t, manager.log, attempt.AttemptID)
			if !ok || settled.ProviderCacheWriteLongInputTokens != tc.wantLong || settled.ProviderCachedInputTokens != 0 ||
				settled.TokenUsageSource != ledger.TokenUsageSourceEstimate || (tc.feeExempt && (!settled.FixedFeeExempt || settled.FixedCostMicrosUSD != 0)) {
				t.Fatalf("recovered token breakdown=%+v", settled)
			}
			stats := manager.RecoveryStats()
			if stats.PendingObserved != 1 || stats.ConservativelySettled != 1 || stats.Failures != 0 {
				t.Fatalf("recovery stats=%#v", stats)
			}
		})
	}
}

// A pending lease is a frozen target snapshot, not only a reserved amount.
// Recovery must settle the exact product surface and account region that was
// admitted; otherwise a restart permanently moves spend into the unattributed
// bucket even though the reservation carried the complete identity.
func TestRecoverPendingLeasePreservesFrozenProviderAttribution(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(map[bool]string{false: "not_started", true: "started"}[started], func(t *testing.T) {
			manager, _, closeLog := newTestManager(t)
			defer closeLog()
			request, err := manager.BeginRequest(context.Background(), "project_recovery_attribution", "request_recovery_attribution")
			if err != nil {
				t.Fatal(err)
			}
			attempt, err := manager.ReserveLeaseDetailed(context.Background(), request, 10_000, LeaseSpec{
				Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: 50,
				PriceSnapshot: testPriceSnapshot(t, domain.BillingModeMetered), PreparedInputTokens: 10, PreparedOutputTokens: 20,
				TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			}, AttemptMetadata{
				RouteID: "route_bigmodel", DeploymentID: "dep_bigmodel", ProviderID: "provider_bigmodel",
				OfferingID: domain.OfferingBigModelCodingPlan, ProfileID: domain.ProfileBigModelCNCodingChat,
				ProviderPrimitive: provider.PrimitiveBigModelChat,
				AccountRegionID:   domain.RegionCN, ProviderModel: "glm-4.5",
			})
			if err != nil {
				t.Fatal(err)
			}
			if started {
				if err := manager.MarkStarted(context.Background(), attempt); err != nil {
					t.Fatal(err)
				}
			}
			if err := manager.RecoverPendingLeases(context.Background()); err != nil {
				t.Fatal(err)
			}
			got, ok := settlementInLog(t, manager.log, attempt.AttemptID)
			if !ok {
				t.Fatal("recovery did not produce a settlement")
			}
			if got.RouteID != attempt.RouteID || got.DeploymentID != attempt.DeploymentID ||
				got.ProviderID != attempt.ProviderID || got.OfferingID != attempt.OfferingID ||
				got.ProfileID != attempt.ProfileID || got.AccountRegionID != attempt.AccountRegionID ||
				got.ProviderModel != attempt.ProviderModel || got.ProviderPrimitive != attempt.ProviderPrimitive {
				t.Fatalf("recovered provider attribution=%#v, want attempt %#v", got, attempt)
			}
			if got.FailurePhase != "accounting" {
				t.Fatalf("recovered failure phase=%q, want accounting", got.FailurePhase)
			}
		})
	}
}

func TestUnknownLeaseRequiresExplicitNoCostGovernanceEvidenceAndStaysUnknown(t *testing.T) {
	manager, state, closeLog := newTestManager(t)
	defer closeLog()
	request, err := manager.BeginRequest(context.Background(), "project_unknown", "request_unknown")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := domain.NewUnknownPriceSnapshot(time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC))
	evidence := &domain.UnknownPricePolicyEvidence{
		PolicyVersion: "unknown-price-v1", ProjectID: request.ProjectID, TokenGuardStatus: "no_cost_dimension",
		ReasonCode: "cost_governance_disabled", InstanceExplicitOptIn: true, CostGovernanceDisabled: true,
	}
	spec := LeaseSpec{Mode: ledger.LeaseModeUnknownAllowed, PriceSnapshot: &snapshot,
		PreparedInputTokens: 10, PreparedOutputTokens: 20, UnknownPolicyEvidence: evidence,
		TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	if _, err := manager.ReserveLeaseDetailed(context.Background(), request, 1, spec, AttemptMetadata{}); !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("unknown lease with cost budget error=%v", err)
	}
	attempt, err := manager.ReserveLeaseDetailed(context.Background(), request, 0, spec, AttemptMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkStarted(context.Background(), attempt); err != nil {
		t.Fatal(err)
	}
	if err := manager.Settle(context.Background(), attempt, Settlement{ProviderInputTokens: 7, ProviderOutputTokens: 9, Outcome: "success"}); err != nil {
		t.Fatal(err)
	}
	balance := state.Balance(request.ProjectID, request.Period.ID, request.Period.TimezoneVersion)
	if balance.ReservedMicrosUSD != 0 || balance.CommittedMicrosUSD != 0 || balance.UnknownAttempts != 1 {
		t.Fatalf("unknown balance=%#v", balance)
	}
}

func TestReservationAndSettlementAreReflectedAtomically(t *testing.T) {
	manager, state, closeLog := newTestManager(t)
	defer closeLog()
	attempt, err := manager.BeginAttempt(context.Background(), "project_1", 1_000, "request_1", 400)
	if err != nil {
		t.Fatal(err)
	}
	balance := state.Balance("project_1", "2026-07-31", 1)
	if balance.ReservedMicrosUSD != 400 || balance.CommittedMicrosUSD != 0 {
		t.Fatalf("unexpected reserved balance: %#v", balance)
	}
	if err := manager.MarkStarted(context.Background(), attempt); err != nil {
		t.Fatal(err)
	}
	if err := manager.Settle(context.Background(), attempt, Settlement{
		CommittedMicrosUSD:   350,
		ProviderInputTokens:  20,
		ProviderOutputTokens: 10,
		Outcome:              "success",
	}); err != nil {
		t.Fatal(err)
	}
	balance = state.Balance("project_1", "2026-07-31", 1)
	if balance.ReservedMicrosUSD != 0 || balance.CommittedMicrosUSD != 350 ||
		balance.InputTokens != 20 || balance.OutputTokens != 10 {
		t.Fatalf("unexpected settled balance: %#v", balance)
	}
}

func TestBudgetCheckIncludesConcurrentReservations(t *testing.T) {
	manager, state, closeLog := newTestManager(t)
	defer closeLog()
	var wait sync.WaitGroup
	wait.Add(2)
	results := make(chan error, 2)
	for index := 0; index < 2; index++ {
		go func(index int) {
			defer wait.Done()
			_, err := manager.BeginAttempt(
				context.Background(),
				"project_1",
				500,
				"request_"+string(rune('a'+index)),
				400,
			)
			results <- err
		}(index)
	}
	wait.Wait()
	close(results)
	var successes, exceeded int
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrExceeded):
			exceeded++
		default:
			t.Fatal(err)
		}
	}
	if successes != 1 || exceeded != 1 {
		t.Fatalf("successes=%d exceeded=%d", successes, exceeded)
	}
	if got := state.Balance("project_1", "2026-07-31", 1).ReservedMicrosUSD; got != 400 {
		t.Fatalf("reserved=%d", got)
	}
}

func TestConcurrentProjectsPreserveLedgerOrder(t *testing.T) {
	manager, state, closeLog := newTestManager(t)
	defer closeLog()
	const projects = 16
	var wait sync.WaitGroup
	errorsByProject := make(chan error, projects)
	for index := 0; index < projects; index++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			projectID := fmt.Sprintf("project_%d", index)
			request, err := manager.BeginRequest(context.Background(), projectID, fmt.Sprintf("request_%d", index))
			if err == nil {
				err = manager.Finalize(context.Background(), request, "success")
			}
			errorsByProject <- err
		}(index)
	}
	wait.Wait()
	close(errorsByProject)
	for err := range errorsByProject {
		if err != nil {
			t.Fatal(err)
		}
	}
	if state.Watermark().Sequence != projects*2 {
		t.Fatalf("watermark=%d", state.Watermark().Sequence)
	}
}

func TestThousandConcurrentReservationsNeverOversell(t *testing.T) {
	manager, state, closeLog := newTestManager(t)
	defer closeLog()
	const requests = 1000
	const budgetLimit = 500
	var wait sync.WaitGroup
	var admitted, rejected int64
	var counters sync.Mutex
	start := make(chan struct{})
	wait.Add(requests)
	for index := range requests {
		go func() {
			defer wait.Done()
			<-start
			_, err := manager.BeginAttempt(
				context.Background(), "project_1", budgetLimit,
				fmt.Sprintf("request_%d", index), 1,
			)
			counters.Lock()
			defer counters.Unlock()
			switch {
			case err == nil:
				admitted++
			case errors.Is(err, ErrExceeded):
				rejected++
			default:
				t.Errorf("reserve: %v", err)
			}
		}()
	}
	close(start)
	wait.Wait()
	balance := state.Balance("project_1", "2026-07-31", 1)
	if admitted != budgetLimit || rejected != requests-budgetLimit ||
		balance.CommittedMicrosUSD+balance.ReservedMicrosUSD > budgetLimit {
		t.Fatalf(
			"admitted=%d rejected=%d committed=%d reserved=%d",
			admitted, rejected, balance.CommittedMicrosUSD, balance.ReservedMicrosUSD,
		)
	}
}

func TestZeroBudgetIsUnlimited(t *testing.T) {
	manager, _, closeLog := newTestManager(t)
	defer closeLog()
	if _, err := manager.BeginAttempt(context.Background(), "project_1", 0, "request_1", 10_000); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetPeriodUsesConfiguredTimezoneAcrossDST(t *testing.T) {
	const zoneName = "America/New_York"
	status := ledger.NewStatus()
	log, err := ledger.OpenWithOptions(filepath.Join(t.TempDir(), "usage.wal"), status, ledger.Options{ChainKey: testChainKey})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	manager, err := New(log, ledger.NewState(), mustResolver(t, zoneName))
	if err != nil {
		t.Fatal(err)
	}
	// The two instants are the repeated 01:30 hour on either side of the 2026
	// fall-back transition. Both must belong to the same local budget day.
	instants := []time.Time{
		time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC),
		time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC),
		time.Date(2026, 11, 2, 5, 1, 0, 0, time.UTC),
	}
	index := 0
	manager.now = func() time.Time { return instants[index] }
	first, err := manager.BeginRequest(context.Background(), "project_1", "request_1")
	if err != nil {
		t.Fatal(err)
	}
	index = 1
	second, err := manager.BeginRequest(context.Background(), "project_1", "request_2")
	if err != nil {
		t.Fatal(err)
	}
	index = 2
	third, err := manager.BeginRequest(context.Background(), "project_1", "request_3")
	if err != nil {
		t.Fatal(err)
	}
	if first.Period.ID != "2026-11-01" || second.Period.ID != first.Period.ID ||
		third.Period.ID != "2026-11-02" {
		t.Fatalf("periods=%q,%q,%q", first.Period.ID, second.Period.ID, third.Period.ID)
	}
	// The identity travels with the request, so a reader of the ledger can
	// state the exact interval without consulting the setting.
	if first.Period.Timezone != zoneName || first.Period.TimezoneVersion == 0 {
		t.Fatalf("period identity = %#v", first.Period)
	}
}

// The manager buckets a request into its accounting period with its own clock. Callers in
// other packages cannot reach the unexported field, so without this option a test that
// pins some other clock still writes into the real current day and its assertion starts
// failing the next day. Guard the injection point.
func TestNewWithOptionsBucketsTheRequestByTheSuppliedClock(t *testing.T) {
	open := func(options Options) *Manager {
		t.Helper()
		// A manager owns its log: two of them applying to one file with separate states
		// wait on each other's sequence forever.
		log, err := ledger.OpenWithOptions(filepath.Join(t.TempDir(), "usage.wal"), ledger.NewStatus(), ledger.Options{ChainKey: testChainKey})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = log.Close() })
		manager, err := NewWithOptions(log, ledger.NewState(), mustResolver(t, "UTC"), options)
		if err != nil {
			t.Fatal(err)
		}
		return manager
	}
	fixed := time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)

	pinned, err := open(Options{Now: func() time.Time { return fixed }}).
		BeginRequest(context.Background(), "project_clock", "req_clock")
	if err != nil {
		t.Fatal(err)
	}
	if pinned.Period.ID != "2021-03-04" {
		t.Fatalf("period bucketed by the wrong clock: %q", pinned.Period.ID)
	}

	// Omitting the option keeps the wall clock, so production behaviour is untouched.
	live, err := open(Options{}).BeginRequest(context.Background(), "project_live", "req_live")
	if err != nil {
		t.Fatal(err)
	}
	if live.Period.ID != time.Now().In(time.UTC).Format("2006-01-02") {
		t.Fatalf("default clock was replaced: %q", live.Period.ID)
	}
}

// mustResolver pins the accounting timezone for a test. Period boundaries are
// the subject here, so the zone has to be stated rather than inherited from
// whatever the host is set to.
func mustResolver(t testing.TB, timezone string) *PeriodResolver {
	t.Helper()
	resolver, err := NewFixedPeriodResolver(timezone)
	if err != nil {
		t.Fatalf("resolver for %s: %v", timezone, err)
	}
	return resolver
}

// A settlement carrying cached tokens has to survive Settle's re-derivation, and
// cost less than the same prompt with nothing served from cache. Before the
// cache-read rate existed the two were identical.
func TestSettlementChargesCachedPromptTokensAtTheCacheReadRate(t *testing.T) {
	manager, state, closeLog := newTestManager(t)
	defer closeLog()
	ctx := context.Background()
	snapshot := testPriceSnapshot(t, domain.BillingModeMetered)
	cost, err := snapshot.Calculate(domain.BilledTokens{Input: 1_000_000, CachedInput: 900_000, Output: 0})
	if err != nil {
		t.Fatal(err)
	}
	uncached, err := snapshot.Calculate(domain.BilledTokens{Input: 1_000_000, CachedInput: 0, Output: 0})
	if err != nil {
		t.Fatal(err)
	}
	if cost.TotalCostMicrosUSD >= uncached.TotalCostMicrosUSD {
		t.Fatalf("cached prompt cost %d is not below the uncached %d", cost.TotalCostMicrosUSD, uncached.TotalCostMicrosUSD)
	}
	request, err := manager.BeginRequest(ctx, "project_cached", "request_cached")
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := manager.ReserveLeaseDetailed(ctx, request, 0, LeaseSpec{
		Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: uncached.TotalCostMicrosUSD,
		PriceSnapshot: snapshot, PreparedInputTokens: 1_000_000,
		TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, AttemptMetadata{DeploymentID: "dep_test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkStarted(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if err := manager.Settle(ctx, attempt, Settlement{
		CommittedMicrosUSD: cost.TotalCostMicrosUSD, ProviderInputTokens: 1_000_000,
		ProviderCachedInputTokens: 900_000, Outcome: "success",
	}); err != nil {
		t.Fatalf("settling a cached attempt at the cache-read rate was refused: %v", err)
	}
	balance := state.Balance("project_cached", request.Period.ID, request.Period.TimezoneVersion)
	if balance.CommittedMicrosUSD != cost.TotalCostMicrosUSD || balance.ReservedMicrosUSD != 0 {
		t.Fatalf("balance=%#v want committed=%d", balance, cost.TotalCostMicrosUSD)
	}
}

// Settlement commits the provider's true cost even when it exceeds the
// attempt's reservation and the project's daily ceiling. This is deliberate,
// not an oversight: the tokens were consumed, so capping the committed value
// would silently refund real spend, and the price-snapshot consistency check
// would reject a capped value as inconsistent with the reported tokens. The
// budget holds the line one step later — the overshoot lands in the balance
// and the next admission refuses. This test pins all three facts so the
// overshoot path stays visibly intentional.
func TestSettlementCommitsTrueCostBeyondTheReservation(t *testing.T) {
	manager, state, closeLog := newTestManager(t)
	defer closeLog()
	snapshot := testPriceSnapshot(t, domain.BillingModeMetered)
	const dailyBudgetMicrosUSD = 100
	request, err := manager.BeginRequest(context.Background(), "project_overshoot", "request_overshoot")
	if err != nil {
		t.Fatal(err)
	}
	// 10 input at 1 micro + 20 output at 2 micros: a 50-micro reservation.
	attempt, err := manager.ReserveLeaseDetailed(context.Background(), request, dailyBudgetMicrosUSD, LeaseSpec{
		Mode: ledger.LeaseModeMetered, ReservationMicrosUSD: 50, PriceSnapshot: snapshot,
		PreparedInputTokens: 10, PreparedOutputTokens: 20,
		TokenGuardPricingViewDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, AttemptMetadata{DeploymentID: "dep_test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkStarted(context.Background(), attempt); err != nil {
		t.Fatal(err)
	}
	// The provider served ten times the estimated output.
	cost, err := snapshot.Calculate(domain.BilledTokens{Input: 10, CachedInput: 0, Output: 200})
	if err != nil {
		t.Fatal(err)
	}
	if cost.TotalCostMicrosUSD <= dailyBudgetMicrosUSD {
		t.Fatalf("fixture no longer overshoots the budget: cost=%d", cost.TotalCostMicrosUSD)
	}
	if err := manager.Settle(context.Background(), attempt, Settlement{
		ProviderInputTokens: 10, ProviderOutputTokens: 200,
		CommittedMicrosUSD: cost.TotalCostMicrosUSD, Outcome: "success",
	}); err != nil {
		t.Fatalf("settling the true cost beyond the reservation must succeed: %v", err)
	}
	balance := state.Balance("project_overshoot", request.Period.ID, request.Period.TimezoneVersion)
	if balance.CommittedMicrosUSD != cost.TotalCostMicrosUSD {
		t.Fatalf("committed=%d, want the true cost %d", balance.CommittedMicrosUSD, cost.TotalCostMicrosUSD)
	}
	if balance.ReservedMicrosUSD != 0 {
		t.Fatalf("settlement left a reservation behind: %d", balance.ReservedMicrosUSD)
	}
	followUp, err := manager.BeginRequest(context.Background(), "project_overshoot", "request_after_overshoot")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ReserveAttemptDetailed(context.Background(), followUp, dailyBudgetMicrosUSD, 1, AttemptMetadata{}); !errors.Is(err, ErrExceeded) {
		t.Fatalf("admission after the overshoot = %v, want ErrExceeded", err)
	}
}

// Force single frames and pairs to contend for an odd-sized batch. Replay
// must see the same charges and no missing terminal events or leaked slots.
func TestConcurrentTerminalPairsMatchReplay(t *testing.T) {
	l, err := ledger.OpenWithOptions(filepath.Join(t.TempDir(), "usage.wal"), ledger.NewStatus(), ledger.Options{
		ChainKey: testChainKey, MaxBatch: 5, QueueCapacity: 9, FlushInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	state := ledger.NewState()
	m, err := New(l, state, mustResolver(t, "UTC"))
	if err != nil {
		t.Fatal(err)
	}
	m.now = func() time.Time { return time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC) }
	const n = 32
	ctx := t.Context()
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			a, err := m.BeginAttempt(ctx, "prj", 0, fmt.Sprintf("r_%d", i), 25)
			if err == nil {
				err = m.MarkStarted(ctx, a)
			}
			s := Settlement{Outcome: "success", CommittedMicrosUSD: 11}
			if err == nil {
				if i%2 == 0 {
					err = m.SettleAndFinalize(ctx, a, s, "success")
				} else if err = m.Settle(ctx, a, s); err == nil {
					err = m.FinalizeRequest(ctx, a, "success")
				}
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	replay := ledger.NewState()
	var prev ledger.Event
	wm, err := l.Replay(ledger.Watermark{}, func(r ledger.Record) error {
		if r.Event.Kind == ledger.EventRequestFinalized {
			var index int
			if _, err := fmt.Sscanf(r.Event.RequestID, "r_%d", &index); err != nil {
				return err
			}
			if index%2 == 0 && (prev.Kind != ledger.EventAttemptSettled || prev.RequestID != r.Event.RequestID) {
				return fmt.Errorf("split pair for %s", r.Event.RequestID)
			}
		}
		prev = r.Event
		return replay.Apply(r)
	})
	if err != nil || wm != state.Watermark() || wm.Sequence != 5*n || m.openRequests.count() != 0 {
		t.Fatalf("replay=%v live=%v open=%d err=%v", wm, state.Watermark(), m.openRequests.count(), err)
	}
	for _, s := range []*ledger.State{state, replay} {
		b := s.Balance("prj", "2026-07-31", 1)
		if b.CommittedMicrosUSD != n*11 || b.ReservedMicrosUSD != 0 || s.PendingReservations() != 0 {
			t.Fatalf("balance=%+v pending=%d", b, s.PendingReservations())
		}
	}
}
