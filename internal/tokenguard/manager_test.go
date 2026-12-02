package tokenguard

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
)

func TestConcurrentSubjectsMaintainIndependentState(t *testing.T) {
	manager, err := New([]domain.TokenGuardPolicy{testPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	const subjects = 64
	var wait sync.WaitGroup
	decisions := make(chan Decision, subjects)
	for index := 0; index < subjects; index++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			decisions <- manager.Admit(Input{
				PolicyID: "guard_1", ProjectID: fmt.Sprintf("p_%d", index), KeyID: "key",
				EstimatedTokens: 101, Now: now,
			})
		}(index)
	}
	wait.Wait()
	close(decisions)
	for decision := range decisions {
		if !decision.Allowed || decision.Status != StatusSuspicious {
			t.Fatalf("decision=%#v", decision)
		}
	}
}

func testPolicy() domain.TokenGuardPolicy {
	return domain.TokenGuardPolicy{
		ID: "guard_1", Name: "strict", Enabled: true, Action: "temporary_block",
		RequestTokens: 100, MinimumSamples: 2, ViolationsBeforeBlock: 2,
		BlockTTL: time.Minute, Cooldown: 30 * time.Second,
	}
}

func TestAttemptCostRecheckDoesNotReacquireNonCostDimensions(t *testing.T) {
	policy := domain.TokenGuardPolicy{
		ID: "guard_cost", Name: "cost", Enabled: true, Action: "temporary_block",
		CostMicrosPerMinute: 100, Concurrency: 1, Revision: 1,
		ViolationsBeforeBlock: 3, MinimumSamples: 2, BlockTTL: time.Minute, Cooldown: time.Minute,
	}
	observePolicy := domain.TokenGuardPolicy{
		ID: "guard_observe", Name: "observe-cost", Enabled: true, Action: "observe",
		CostMicrosPerMinute: 100, Concurrency: 1, Revision: 1,
	}
	manager, err := New([]domain.TokenGuardPolicy{policy, observePolicy})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC)
	decision, lease := manager.Acquire(Input{
		PolicyID: policy.ID, ProjectID: "prj", KeyID: "key", EstimatedTokens: 10,
		EstimatedCostMicrosUSD: 50, Now: now,
	})
	if !decision.Allowed || lease == nil || !manager.HasCostDimension(policy.ID) {
		t.Fatalf("decision=%#v lease=%#v", decision, lease)
	}
	if decision := manager.RecheckCost(lease, 90, now.Add(time.Second)); !decision.Allowed {
		t.Fatalf("safe recheck=%#v", decision)
	}
	if decision := manager.RecheckCost(lease, 101, now.Add(2*time.Second)); decision.Allowed || decision.Reason != "cost_per_minute" {
		t.Fatalf("unsafe recheck=%#v", decision)
	}
	lease.Release()

	// Regression for 261202-F-29: observe/alert policies must not hard-block on
	// RecheckCost (matching Admit's non-blocking contract).
	obsDecision, obsLease := manager.Acquire(Input{
		PolicyID: observePolicy.ID, ProjectID: "prj_obs", KeyID: "key_obs", EstimatedTokens: 10,
		EstimatedCostMicrosUSD: 50, Now: now,
	})
	if !obsDecision.Allowed || obsLease == nil {
		t.Fatalf("observe acquire=%#v", obsDecision)
	}
	if recheck := manager.RecheckCost(obsLease, 150, now.Add(time.Second)); !recheck.Allowed || recheck.Reason != "cost_per_minute" {
		t.Fatalf("observe RecheckCost=%#v, want Allowed=true Reason=cost_per_minute", recheck)
	}
	obsLease.Release()
}

func TestCostLimitRejectsOverflowAtAdmissionAndRecheck(t *testing.T) {
	policy := domain.TokenGuardPolicy{
		ID: "guard_cost", Name: "cost", Enabled: true, Action: "temporary_block",
		CostMicrosPerMinute: math.MaxInt64, Revision: 1,
		ViolationsBeforeBlock: 3, MinimumSamples: 2, BlockTTL: time.Minute, Cooldown: time.Minute,
	}
	manager, err := New([]domain.TokenGuardPolicy{policy})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC)
	input := Input{PolicyID: policy.ID, ProjectID: "prj", KeyID: "key", EstimatedCostMicrosUSD: math.MaxInt64 - 1, Now: now}
	first := manager.Admit(input)
	if !first.Allowed || first.Reason != "" {
		t.Fatalf("first = %+v", first)
	}
	input.EstimatedCostMicrosUSD = 1
	atLimit, lease := manager.Acquire(input)
	if !atLimit.Allowed || atLimit.Reason != "" || lease == nil {
		t.Fatalf("at limit = %+v", atLimit)
	}
	defer lease.Release()
	if decision := manager.RecheckCost(lease, 2, now); decision.Allowed || decision.Reason != "cost_per_minute" {
		t.Fatalf("recheck = %+v", decision)
	}
	if overLimit := manager.Admit(input); overLimit.Reason != "cost_per_minute" {
		t.Fatalf("admission = %+v", overLimit)
	}
}

func TestSingleViolationDoesNotBlockAndRepeatedViolationDoes(t *testing.T) {
	manager, err := New([]domain.TokenGuardPolicy{testPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{
		PolicyID: "guard_1", ProjectID: "project_1", KeyID: "key_1",
		EstimatedTokens: 101, Now: now,
	}
	first := manager.Admit(input)
	if !first.Allowed || first.Status != StatusSuspicious {
		t.Fatalf("first=%#v", first)
	}
	input.Now = now.Add(time.Second)
	second := manager.Admit(input)
	if second.Allowed || second.Status != StatusTemporarilyBlocked {
		t.Fatalf("second=%#v", second)
	}
	input.Now = now.Add(2 * time.Second)
	if decision := manager.Admit(input); decision.Allowed {
		t.Fatal("blocked key was admitted")
	}
}

func TestTemporaryBlockAutomaticallyRecovers(t *testing.T) {
	manager, _ := New([]domain.TokenGuardPolicy{testPolicy()})
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: "guard_1", ProjectID: "p", KeyID: "k", EstimatedTokens: 101, Now: now}
	manager.Admit(input)
	input.Now = now.Add(time.Second)
	manager.Admit(input)
	input.EstimatedTokens = 1
	input.Now = now.Add(time.Minute + 2*time.Second)
	if decision := manager.Admit(input); !decision.Allowed || decision.Status != StatusNormal {
		t.Fatalf("decision=%#v", decision)
	}
}

func TestUnblockProjectClearsEveryKeyOnlyInThatProject(t *testing.T) {
	manager, _ := New([]domain.TokenGuardPolicy{testPolicy()})
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	for _, subject := range []struct{ project, key string }{{"p1", "k1"}, {"p1", "k2"}, {"p2", "k3"}} {
		input := Input{PolicyID: "guard_1", ProjectID: subject.project, KeyID: subject.key, EstimatedTokens: 101, Now: now}
		manager.Admit(input)
		input.Now = now.Add(time.Second)
		manager.Admit(input)
	}
	if count := manager.UnblockProject("p1"); count != 2 {
		t.Fatalf("unblocked=%d", count)
	}
	for _, key := range []string{"k1", "k2"} {
		decision := manager.Admit(Input{PolicyID: "guard_1", ProjectID: "p1", KeyID: key, EstimatedTokens: 1, Now: now.Add(2 * time.Second)})
		if !decision.Allowed || decision.Status != StatusNormal {
			t.Fatalf("key %s remained blocked: %#v", key, decision)
		}
	}
	if decision := manager.Admit(Input{PolicyID: "guard_1", ProjectID: "p2", KeyID: "k3", EstimatedTokens: 1, Now: now.Add(2 * time.Second)}); decision.Allowed {
		t.Fatalf("other project was unblocked: %#v", decision)
	}
}

func TestRejectedRequestsDoNotFeedRollingWindow(t *testing.T) {
	policy := testPolicy()
	policy.RequestTokens = 0
	policy.TokensPerMinute = 100
	manager, _ := New([]domain.TokenGuardPolicy{policy})
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", EstimatedTokens: 60, Now: now}
	if decision := manager.Admit(input); !decision.Allowed {
		t.Fatal(decision)
	}
	input.Now = now.Add(time.Second)
	if decision := manager.Admit(input); !decision.Allowed {
		t.Fatal("first threshold violation should only be suspicious")
	}
	input.Now = now.Add(2 * time.Second)
	if decision := manager.Admit(input); decision.Allowed {
		t.Fatal("repeated violation should block")
	}
	input.Now = now.Add(3 * time.Second)
	if decision := manager.Admit(input); decision.Allowed {
		t.Fatal("rejections must not clear or inflate the block")
	}
}

func TestAlertDeduplicatesWithinCooldown(t *testing.T) {
	policy := testPolicy()
	policy.Action = "alert"
	manager, _ := New([]domain.TokenGuardPolicy{policy})
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", EstimatedTokens: 101, Now: now}
	manager.Admit(input)
	input.Now = now.Add(time.Second)
	manager.Admit(input)
	if got := len(manager.events); got != 1 {
		t.Fatalf("events=%d", got)
	}
}

func TestAcquireCountsConcurrencyAtomicallyAndReleaseIsIdempotent(t *testing.T) {
	policy := domain.TokenGuardPolicy{ID: "guard", Name: "guard", Enabled: true, Action: "alert", Concurrency: 1}
	manager, _ := New([]domain.TokenGuardPolicy{policy})
	input := Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", Now: time.Now()}
	first, lease := manager.Acquire(input)
	if !first.Allowed || first.Reason != "" || lease == nil {
		t.Fatalf("first=%#v lease=%v", first, lease)
	}
	second, secondLease := manager.Acquire(input)
	if !second.Allowed || second.Reason != "concurrency" || secondLease == nil {
		t.Fatalf("second=%#v", second)
	}
	lease.Release()
	lease.Release()
	secondLease.Release()
	third, thirdLease := manager.Acquire(input)
	if !third.Allowed || third.Reason != "" {
		t.Fatalf("third=%#v", third)
	}
	thirdLease.Release()
}

func TestCheckpointV2RestoresLiveBlockAndV1Baseline(t *testing.T) {
	policy := testPolicy()
	manager, _ := New([]domain.TokenGuardPolicy{policy})
	now := time.Now().UTC()
	input := Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", EstimatedTokens: 101, Now: now}
	manager.Admit(input)
	input.Now = now.Add(time.Second)
	if decision := manager.Admit(input); decision.Allowed {
		t.Fatal("expected block")
	}
	payload, err := manager.MarshalCheckpoint()
	if err != nil || !strings.Contains(string(payload), `"version":2`) {
		t.Fatalf("checkpoint=%s err=%v", payload, err)
	}
	restored, _ := New([]domain.TokenGuardPolicy{policy})
	if err := restored.RestoreCheckpoint(payload); err != nil {
		t.Fatal(err)
	}
	input.Now = now.Add(2 * time.Second)
	if decision := restored.Admit(input); decision.Allowed || decision.Reason != "temporary_block" {
		t.Fatalf("restored=%#v", decision)
	}

	ewma := ewmaPolicy()
	legacy, _ := New([]domain.TokenGuardPolicy{ewma})
	v1 := fmt.Sprintf(`{"version":1,"subjects":[{"policy_id":%q,"policy_revision":0,"project_id":"p","key_id":"k","baseline":{"started_at":%q,"window_start":%q,"samples":10,"rpm":1,"tpm":1,"tokens_per_request":1,"cost_per_minute":1,"initialized":true}}]}`, ewma.ID, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err := legacy.RestoreCheckpoint([]byte(v1)); err != nil {
		t.Fatalf("v1 restore: %v", err)
	}
}

func TestDroppedEventsCountedAndIdleSubjectsPrunedSafely(t *testing.T) {
	policy := domain.TokenGuardPolicy{ID: "guard", Name: "guard", Enabled: true, Action: "alert", RequestTokens: 1}
	manager, _ := New([]domain.TokenGuardPolicy{policy})
	now := time.Now()
	for index := 0; index < 300; index++ {
		manager.Admit(Input{PolicyID: policy.ID, ProjectID: fmt.Sprintf("p%d", index), KeyID: "k", EstimatedTokens: 2, Now: now})
	}
	if manager.DroppedEvents() == 0 {
		t.Fatal("full event channel was not observable")
	}
	manager2, _ := New([]domain.TokenGuardPolicy{policy})
	manager2.Admit(Input{PolicyID: policy.ID, ProjectID: "idle", KeyID: "k", Now: now})
	if removed := manager2.PruneIdle(now.Add(3*time.Hour), 2*time.Hour); removed != 1 {
		t.Fatalf("removed=%d", removed)
	}
	_, lease := manager2.Acquire(Input{PolicyID: policy.ID, ProjectID: "active", KeyID: "k", Now: now})
	if removed := manager2.PruneIdle(now.Add(3*time.Hour), 2*time.Hour); removed != 0 {
		t.Fatalf("active removed=%d", removed)
	}
	lease.Release()
}

func TestErrorRateUsesCompletedAcceptedRequests(t *testing.T) {
	policy := testPolicy()
	policy.Action = "alert"
	policy.RequestTokens = 0
	policy.ErrorRate = 0.5
	policy.MinimumSamples = 2
	manager, _ := New([]domain.TokenGuardPolicy{policy})
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", EstimatedTokens: 1, Now: now}
	manager.Admit(input)
	manager.Complete(policy.ID, "p", "k", now, true)
	input.Now = now.Add(time.Second)
	manager.Admit(input)
	manager.Complete(policy.ID, "p", "k", input.Now, true)
	input.Now = now.Add(2 * time.Second)
	decision := manager.Admit(input)
	if !decision.Allowed || decision.Reason != "error_rate" {
		t.Fatalf("decision=%#v", decision)
	}
}

func ewmaPolicy() domain.TokenGuardPolicy {
	return domain.TokenGuardPolicy{
		ID: "guard_ewma", Name: "EWMA", Enabled: true, Action: "temporary_block",
		ViolationsBeforeBlock: 2, BlockTTL: time.Minute, Cooldown: time.Minute,
		EWMAEnabled: true, EWMAAlpha: 0.5, EWMAMultiplier: 2,
		EWMAMinimumSamples: 10, EWMAWarmup: 10 * time.Second,
		EWMAEvaluationWindow: 10 * time.Second, EWMACooldown: time.Minute,
		EWMAAbsoluteRPM: 100,
	}
}

func TestEWMAConfigurationRequiresSafeDetectOnlyBounds(t *testing.T) {
	for name, mutate := range map[string]func(*domain.TokenGuardPolicy){
		"alpha":      func(policy *domain.TokenGuardPolicy) { policy.EWMAAlpha = 0 },
		"multiplier": func(policy *domain.TokenGuardPolicy) { policy.EWMAMultiplier = 1 },
		"samples":    func(policy *domain.TokenGuardPolicy) { policy.EWMAMinimumSamples = 9 },
		"window":     func(policy *domain.TokenGuardPolicy) { policy.EWMAEvaluationWindow = 11 * time.Second },
		"warmup":     func(policy *domain.TokenGuardPolicy) { policy.EWMAWarmup = time.Second },
		"cooldown":   func(policy *domain.TokenGuardPolicy) { policy.EWMACooldown = 0 },
		"no floors":  func(policy *domain.TokenGuardPolicy) { policy.EWMAAbsoluteRPM = 0 },
		"negative":   func(policy *domain.TokenGuardPolicy) { policy.EWMAAbsoluteTPM = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			policy := ewmaPolicy()
			mutate(&policy)
			if _, err := New([]domain.TokenGuardPolicy{policy}); err == nil {
				t.Fatal("unsafe EWMA configuration was accepted")
			}
		})
	}
}

func TestEWMADetectsCompletedWindowButNeverBlocks(t *testing.T) {
	policy := ewmaPolicy()
	manager, err := New([]domain.TokenGuardPolicy{policy})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", EstimatedTokens: 1}
	// Ten requests in the first window establish a 60 RPM baseline.
	for index := 0; index < 10; index++ {
		input.Now = start.Add(time.Duration(index) * time.Second)
		if decision := manager.Admit(input); !decision.Allowed || decision.Reason != "" {
			t.Fatalf("warmup decision %d=%#v", index, decision)
		}
	}
	// Ten requests in the next window evaluate to 60 RPM too; use 20 requests
	// in the following completed window to exceed both floor and multiplier.
	input.Now = start.Add(10 * time.Second)
	manager.Admit(input) // advances and records the first request in window 2
	for index := 1; index < 10; index++ {
		input.Now = start.Add(10*time.Second + time.Duration(index)*time.Second)
		manager.Admit(input)
	}
	input.Now = start.Add(20 * time.Second)
	manager.Admit(input) // advances the normal window
	for index := 1; index <= 20; index++ {
		input.Now = start.Add(20*time.Second + time.Duration(index)*400*time.Millisecond)
		manager.Admit(input)
	}
	input.Now = start.Add(30 * time.Second)
	decision := manager.Admit(input)
	if !decision.Allowed || decision.Status != StatusSuspicious || decision.Reason != "ewma_rpm" {
		t.Fatalf("detect-only decision=%#v", decision)
	}
	// Repeated anomalous windows remain allowed even though the fixed-threshold
	// action for this policy is temporary_block.
	for window := 3; window < 6; window++ {
		for index := 1; index < 20; index++ {
			input.Now = start.Add(time.Duration(window)*10*time.Second + time.Duration(index)*400*time.Millisecond)
			if current := manager.Admit(input); !current.Allowed {
				t.Fatalf("EWMA blocked at window=%d index=%d: %#v", window, index, current)
			}
		}
		input.Now = start.Add(time.Duration(window+1) * 10 * time.Second)
		if current := manager.Admit(input); !current.Allowed {
			t.Fatalf("EWMA boundary blocked: %#v", current)
		}
	}
	select {
	case event := <-manager.Events():
		if event.Type != "token_guard_ewma_detected" || event.Reason != "ewma_rpm" || event.Status != StatusSuspicious {
			t.Fatalf("unexpected EWMA event: %#v", event)
		}
	default:
		t.Fatal("EWMA did not emit a detect-only event")
	}
	select {
	case duplicate := <-manager.Events():
		t.Fatalf("EWMA cooldown did not deduplicate event: %#v", duplicate)
	default:
	}
}

func TestEWMARelativeRulesCoverRPMTPMAverageTokensAndCost(t *testing.T) {
	started := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	baseline := ewmaBaseline{
		StartedAt: started, WindowStart: started, Samples: 100, Initialized: true,
		RPM: 10, TPM: 100, TokensPerRequest: 10, CostPerMinute: 100,
	}
	basePolicy := ewmaPolicy()
	basePolicy.EWMAMinimumSamples = 10
	basePolicy.EWMAWarmup = 10 * time.Second
	basePolicy.EWMAMultiplier = 2
	for _, test := range []struct {
		name   string
		policy domain.TokenGuardPolicy
		window ewmaWindow
		want   string
	}{
		{"rpm", func() domain.TokenGuardPolicy { p := basePolicy; p.EWMAAbsoluteRPM = 15; return p }(), ewmaWindow{rpm: 21}, "ewma_rpm"},
		{"tpm", func() domain.TokenGuardPolicy {
			p := basePolicy
			p.EWMAAbsoluteRPM = 0
			p.EWMAAbsoluteTPM = 150
			return p
		}(), ewmaWindow{tpm: 201}, "ewma_tpm"},
		{"average tokens", func() domain.TokenGuardPolicy {
			p := basePolicy
			p.EWMAAbsoluteRPM = 0
			p.EWMAAbsoluteTokensPerRequest = 15
			return p
		}(), ewmaWindow{tokensPerRequest: 21}, "ewma_tokens_per_request"},
		{"cost", func() domain.TokenGuardPolicy {
			p := basePolicy
			p.EWMAAbsoluteRPM = 0
			p.EWMAAbsoluteCostMicrosPerMinute = 150
			return p
		}(), ewmaWindow{costPerMinute: 201}, "ewma_cost_rate"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ewmaViolationReason(test.policy, baseline, test.window, started.Add(20*time.Second)); got != test.want {
				t.Fatalf("reason=%q want=%q", got, test.want)
			}
		})
	}
}

func TestEWMAAbsoluteFloorAndCheckpointRecovery(t *testing.T) {
	policy := ewmaPolicy()
	policy.EWMAAbsoluteRPM = 1_000 // the relative spike remains below the floor
	manager, _ := New([]domain.TokenGuardPolicy{policy})
	start := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", EstimatedTokens: 1}
	for index := 0; index < 10; index++ {
		input.Now = start.Add(time.Duration(index) * time.Second)
		manager.Admit(input)
	}
	input.Now = start.Add(10 * time.Second)
	manager.Admit(input)
	payload, err := manager.MarshalCheckpoint()
	if err != nil {
		t.Fatal(err)
	}
	restored, _ := New([]domain.TokenGuardPolicy{policy})
	if err := restored.RestoreCheckpoint(payload); err != nil {
		t.Fatal(err)
	}
	reencoded, err := restored.MarshalCheckpoint()
	if err != nil || string(reencoded) != string(payload) {
		t.Fatalf("checkpoint changed after restore: err=%v\n%s\n%s", err, payload, reencoded)
	}
	if err := restored.RestoreCheckpoint([]byte(`{"version":1,"subjects":[{"policy_id":"guard_ewma"}]}`)); err == nil {
		t.Fatal("corrupt baseline checkpoint was accepted")
	}
}

func TestPolicyRevisionChangeDropsBaseline(t *testing.T) {
	policy := ewmaPolicy()
	manager, _ := New([]domain.TokenGuardPolicy{policy})
	start := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	for index := 0; index <= 10; index++ {
		manager.Admit(Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", EstimatedTokens: 1, Now: start.Add(time.Duration(index) * time.Second)})
	}
	before, _ := manager.MarshalCheckpoint()
	if !strings.Contains(string(before), `"subjects":[{`) {
		t.Fatalf("baseline was not checkpointed: %s", before)
	}
	policy.Revision++
	if err := manager.ReplacePolicies([]domain.TokenGuardPolicy{policy}); err != nil {
		t.Fatal(err)
	}
	after, _ := manager.MarshalCheckpoint()
	if strings.Contains(string(after), `"subjects":[{`) {
		t.Fatalf("stale revision baseline survived: %s", after)
	}
}

func TestFixedThresholdAnomalyCannotPoisonEWMABaseline(t *testing.T) {
	policy := ewmaPolicy()
	policy.Action = "alert"
	policy.RequestTokens = 100
	manager, _ := New([]domain.TokenGuardPolicy{policy})
	start := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", EstimatedTokens: 1}
	for index := 0; index < 10; index++ {
		input.Now = start.Add(time.Duration(index) * time.Second)
		manager.Admit(input)
	}
	input.Now = start.Add(10 * time.Second)
	manager.Admit(input)
	manager.metadataMu.RLock()
	subject := manager.subjects["p:k"]
	manager.metadataMu.RUnlock()
	subject.mu.Lock()
	baselineSamples := subject.baseline.Samples
	subject.mu.Unlock()
	if baselineSamples != 10 {
		t.Fatalf("baseline samples=%d", baselineSamples)
	}
	for index := 1; index < 10; index++ {
		input.Now = start.Add(10*time.Second + time.Duration(index)*time.Second)
		input.EstimatedTokens = 101
		decision := manager.Admit(input)
		if !decision.Allowed || decision.Reason != "request_tokens" {
			t.Fatalf("hard detect decision=%#v", decision)
		}
	}
	input.Now = start.Add(20 * time.Second)
	input.EstimatedTokens = 1
	manager.Admit(input)
	subject.mu.Lock()
	got := subject.baseline.Samples
	subject.mu.Unlock()
	if got != baselineSamples {
		t.Fatalf("tainted fixed-threshold window changed baseline samples: before=%d after=%d", baselineSamples, got)
	}
}

// MarshalCheckpoint decides what is still worth persisting — a block that has
// expired and a cooldown that has passed are deliberately dropped rather than
// written out to be revived at the next start. That decision read the wall
// clock, so the "still live" and "already expired" branches were the same
// branch as far as any test could tell.
func TestCheckpointOmitsStateThatHasAlreadyExpired(t *testing.T) {
	policy := testPolicy()
	now := time.Now().UTC()
	clock := now
	manager, err := NewWithClock([]domain.TokenGuardPolicy{policy}, func() time.Time { return clock })
	if err != nil {
		t.Fatal(err)
	}
	input := Input{PolicyID: policy.ID, ProjectID: "p", KeyID: "k", EstimatedTokens: 101, Now: now}
	manager.Admit(input)
	input.Now = now.Add(time.Second)
	if decision := manager.Admit(input); decision.Allowed {
		t.Fatal("expected the second violation to block")
	}

	live, err := manager.MarshalCheckpoint()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(live), `"key_id":"k"`) {
		t.Fatalf("a live block was left out of the checkpoint: %s", live)
	}

	clock = now.Add(policy.BlockTTL).Add(policy.Cooldown).Add(time.Hour)
	expired, err := manager.MarshalCheckpoint()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(expired), `"key_id":"k"`) {
		t.Fatalf("expired state was persisted to be revived at the next start: %s", expired)
	}
}

// The mirror of the redaction case: a Project naming a policy the live
// snapshot does not hold was admitted unconditionally — allowed=true,
// status=normal — which is every limit the Project is supposed to be under
// silently not applying.
func TestAMissingPolicyRefusesInsteadOfAdmittingUnconditionally(t *testing.T) {
	manager, err := New([]domain.TokenGuardPolicy{testPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)

	absent := Input{PolicyID: "tgp_not_in_this_snapshot", ProjectID: "prj_1", KeyID: "key_1", EstimatedTokens: 10, Now: now}
	decision, lease := manager.Acquire(absent)
	if decision.Allowed {
		t.Fatalf("named-but-absent policy was admitted: %#v", decision)
	}
	if decision.Reason != ReasonPolicyUnavailable {
		t.Fatalf("refusal reason=%q, which does not tell the operator the snapshot is short a policy", decision.Reason)
	}
	if lease != nil {
		t.Fatal("a refused admission handed out a concurrency lease")
	}
	if decision := manager.Admit(absent); decision.Allowed {
		t.Fatalf("the non-holding path admitted it: %#v", decision)
	}

	// A Project with no policy is unconstrained on purpose and keeps working.
	none := Input{PolicyID: "", ProjectID: "prj_1", KeyID: "key_1", EstimatedTokens: 10, Now: now}
	if decision, _ := manager.Acquire(none); !decision.Allowed {
		t.Fatalf("no-policy project was refused: %#v", decision)
	}
}

// Retract takes back what an admission counted, for a request Halro will try
// again itself. Release does not: the same two violating admissions that block
// a key when released leave it merely suspicious when the first is retracted.
func TestRetractTakesBackTheAdmissionReleaseKeeps(t *testing.T) {
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	violating := Input{PolicyID: "guard_1", ProjectID: "project_1", KeyID: "key_1", EstimatedTokens: 101}
	run := func(retract bool) Decision {
		manager, err := New([]domain.TokenGuardPolicy{testPolicy()})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			input := violating
			input.Now = now.Add(time.Duration(i) * time.Second)
			decision, lease := manager.Acquire(input)
			if !decision.Allowed {
				return decision
			}
			if retract {
				lease.Retract()
			} else {
				lease.Release()
			}
		}
		input := violating
		input.Now = now.Add(5 * time.Second)
		decision, lease := manager.Acquire(input)
		lease.Release()
		return decision
	}
	if released := run(false); released.Allowed || released.Status != StatusTemporarilyBlocked {
		t.Fatalf("released admissions should still count toward a block: %#v", released)
	}
	if retracted := run(true); !retracted.Allowed || retracted.Status != StatusSuspicious {
		t.Fatalf("retracted admissions were still counted: %#v", retracted)
	}
}

// A retraction undoes the window sample but not a violation another admission
// has since built on: once the state has moved on, that admission's view stands.
func TestRetractLeavesALaterViolationInPlace(t *testing.T) {
	manager, err := New([]domain.TokenGuardPolicy{testPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: "guard_1", ProjectID: "project_1", KeyID: "key_1", EstimatedTokens: 101, Now: now}
	first, firstLease := manager.Acquire(input)
	if !first.Allowed {
		t.Fatalf("first=%#v", first)
	}
	// A second, unrelated small request is admitted while the first is held.
	small := input
	small.EstimatedTokens, small.Now = 1, now.Add(time.Second)
	_, smallLease := manager.Acquire(small)
	smallLease.Release()
	// A third violating request is admitted before the first is retracted.
	input.Now = now.Add(2 * time.Second)
	second, secondLease := manager.Acquire(input)
	if second.Allowed {
		t.Fatalf("two violations with two samples should block: %#v", second)
	}
	secondLease.Release()
	firstLease.Retract()
	input.Now = now.Add(3 * time.Second)
	if decision, _ := manager.Acquire(input); decision.Allowed {
		t.Fatalf("the retraction undid a block another admission caused: %#v", decision)
	}
}

// The violation a retracted admission raised is taken back too. With three
// violations needed to block, two retracted retries followed by two real
// violating requests must leave the key where those two alone would: suspicious,
// not blocked.
func TestRetractTakesBackTheViolationItRaised(t *testing.T) {
	policy := testPolicy()
	policy.ViolationsBeforeBlock = 3
	manager, err := New([]domain.TokenGuardPolicy{policy})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: "guard_1", ProjectID: "project_1", KeyID: "key_1", EstimatedTokens: 101}
	for i := 0; i < 2; i++ {
		input.Now = now.Add(time.Duration(i) * time.Second)
		decision, lease := manager.Acquire(input)
		if !decision.Allowed {
			t.Fatalf("retry %d=%#v", i, decision)
		}
		lease.Retract()
	}
	for i := 0; i < 2; i++ {
		input.Now = now.Add(time.Duration(5+i) * time.Second)
		decision, lease := manager.Acquire(input)
		if !decision.Allowed || decision.Status != StatusSuspicious {
			t.Fatalf("real request %d=%#v, want admitted as suspicious", i, decision)
		}
		lease.Release()
	}
}

// Two admissions of the same key that overlap — both violating, both retracted
// later, the first one first — must each take back only their own violation.
// Restoring a snapshot instead let the second put back the first one's, so a
// violation outlived both admissions and the next retries blocked the key.
func TestOverlappingRetractionsEachTakeBackTheirOwnViolation(t *testing.T) {
	policy := testPolicy()
	policy.ViolationsBeforeBlock = 3
	manager, err := New([]domain.TokenGuardPolicy{policy})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	input := Input{PolicyID: "guard_1", ProjectID: "project_1", KeyID: "key_1", EstimatedTokens: 101, Now: now}
	first, a := manager.Acquire(input)
	input.Now = now.Add(time.Second)
	second, b := manager.Acquire(input)
	if !first.Allowed || !second.Allowed {
		t.Fatalf("first=%#v second=%#v", first, second)
	}
	a.Retract()
	b.Retract()
	// With both withdrawn, two real violating requests are the first and the
	// second violation: suspicious, not blocked.
	for i := 0; i < 2; i++ {
		input.Now = now.Add(time.Duration(5+i) * time.Second)
		decision, lease := manager.Acquire(input)
		if !decision.Allowed || decision.Status != StatusSuspicious {
			t.Fatalf("real request %d=%#v: a withdrawn violation was still counted", i, decision)
		}
		lease.Release()
	}
}
