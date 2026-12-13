package gateway

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/anthropicapi"
	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/requestmeta"
)

func TestRecoveryClosesInterruptedRequests(t *testing.T) {
	for _, stage := range []string{"accepted", "started", "paid", "finalized"} {
		f := newFixture(t, 10000)
		defer f.close()
		ctx := context.Background()
		req, err := f.accounting.BeginRequest(ctx, "project_1", "req")
		if err != nil {
			t.Fatal(err)
		}
		if stage != "accepted" {
			a, err := f.accounting.ReserveAttempt(ctx, req, 10000, 43)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.accounting.MarkStarted(ctx, a); err != nil {
				t.Fatal(err)
			}
			if stage == "paid" || stage == "finalized" {
				if err = f.accounting.Settle(ctx, a, budget.Settlement{Outcome: "success", ProviderInputTokens: 10, ProviderOutputTokens: 5, CommittedMicrosUSD: 20}); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "finalized" {
				if err = f.accounting.Finalize(ctx, req, "success"); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err = f.accounting.RecoverPendingLeases(ctx); err != nil {
			t.Fatal(err)
		}
		active := activeRequestsAfterReplay(t, f.log)
		t.Logf("%s active=%d pending=%d", stage, active, f.state.PendingReservations())
		if active != 0 || f.state.PendingReservations() != 0 {
			t.Error("orphan active")
		}
	}
}

func TestAnthropicMissingOutputKeepsReportedInput(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixtureWithPrice(t, 1000000, 2)
	defer closeFixture()
	fake.response = []byte(`{"id":"msg_a","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-provider","stop_reason":"end_turn","usage":{"input_tokens":50,"cache_read_input_tokens":100}}`)
	req, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, req)
	if err != nil {
		t.Fatal(err)
	}
	events := settlementsInLog(t, fake.ledgerLog)
	if len(events) != 1 {
		t.Fatalf("got %d settlements", len(events))
	}
	for _, e := range events {
		t.Logf("settled input=%d cached=%d output=%d cost=%d estimated=%t", e.ProviderInputTokens, e.ProviderCachedInputTokens, e.ProviderOutputTokens, *e.CommittedMicrosUSD, e.TokenEstimated)
		if e.ProviderInputTokens != 150 || e.ProviderCachedInputTokens != 100 || e.EstimatedOutputTokens != 16 || !e.CostEstimated {
			t.Error("dropped reported input")
		}
	}
}

func TestProviderPanicWithRunRecoversAndReplays(t *testing.T) {
	f := newFixtureShaped(t, 1_000, ledger.Options{}, nil, func(project *domain.Project) {
		project.RunGovernance = testRunGovernanceConfig()
	}, nil)
	defer f.close()
	f.key.Scopes = []domain.GatewayScope{domain.GatewayScopeInference, domain.GatewayScopeRunAttach}
	if err := f.service.auth.Refresh(context.Background(), source{keys: []domain.GatewayKey{f.key}, projects: []domain.Project{f.project}}); err != nil {
		t.Fatal(err)
	}
	workUnit, _, err := f.accounting.CreateWorkUnit(context.Background(), f.project.ID, f.key.ID, 10, gatewayGovernanceIntent("wu"))
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := f.accounting.CreateRun(context.Background(), f.project.ID, f.key.ID, workUnit.ID, 1_000, time.Hour, 10, gatewayGovernanceIntent("run"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := requestmeta.WithRunID(context.Background(), run.ID)

	f.adapter.started = make(chan struct{})
	close(f.adapter.started)
	func() {
		defer func() { t.Logf("adapter panic=%v", recover()) }()
		_, err = f.service.Chat(ctx, f.plaintext, chatRequest())
		t.Fatalf("expected mock panic, chat err=%v", err)
	}()
	state := ledger.NewState()
	_, err = f.log.Replay(ledger.Watermark{}, func(r ledger.Record) error {
		t.Logf("kind=%v outcome=%s", r.Event.Kind, r.Event.Outcome)
		return state.Apply(r)
	})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := budget.New(f.log, state, mustResolver(t, "UTC"))
	if err != nil {
		t.Fatal(err)
	}
	if state.PendingReservations() != 0 || activeRequestsAfterReplay(t, f.log) != 0 {
		t.Fatal("interrupted attempt left open")
	}
	settled := settlementsInLog(t, f.log)
	if len(settled) != 1 || !settled[0].CostEstimated || *settled[0].CommittedMicrosUSD != 43 {
		t.Fatalf("interrupted charge: %+v", settled)
	}
	err = manager.RecoverPendingLeases(context.Background())
	after := ledger.NewState()
	_, replay := f.log.Replay(ledger.Watermark{}, after.Apply)
	t.Logf("recover=%v replay=%v pending=%d", err, replay, after.PendingReservations())
	if err != nil || replay != nil || after.PendingReservations() != 0 {
		t.Error("ledger unrecoverable")
	}
}
