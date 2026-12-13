package gateway

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	openaiwire "github.com/akz142857/Halro/internal/compatibility/openai"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/semantic"
	"github.com/akz142857/Halro/internal/usage"
)

// Exercise the real reservation, settlement, WAL replay and both dashboard
// buckets. These figures are micro-USD at 1 per input and 2 per output.
func TestUsageEvidenceReachesLedgerAndDashboard(t *testing.T) {
	for _, tc := range []struct {
		name, raw                          string
		stream                             bool
		in, out, estimatedIn, estimatedOut int64
		source                             ledger.TokenUsageSource
	}{
		{"missing", "null", false, 3, 20, 3, 20, ledger.TokenUsageSourceEstimate},
		{"empty", "{}", false, 3, 20, 3, 20, ledger.TokenUsageSourceEstimate},
		{"null counters", `{"prompt_tokens":null,"completion_tokens":null}`, false, 3, 20, 3, 20, ledger.TokenUsageSourceEstimate},
		{"zero total", `{"total_tokens":0}`, false, 0, 0, 0, 0, ledger.TokenUsageSourceNone},
		{"explicit zero", `{"prompt_tokens":0,"completion_tokens":0}`, false, 0, 0, 0, 0, ledger.TokenUsageSourceNone},
		{"derived output", `{"prompt_tokens":10,"total_tokens":15}`, false, 10, 5, 0, 0, ledger.TokenUsageSourceProvider},
		{"derived input", `{"completion_tokens":5,"total_tokens":15}`, false, 10, 5, 0, 0, ledger.TokenUsageSourceProvider},
		{"total only", `{"total_tokens":15}`, false, 3, 12, 3, 12, ledger.TokenUsageSourceEstimate},
		{"missing input", `{"completion_tokens":5}`, false, 3, 5, 3, 0, ledger.TokenUsageSourceMixedInput},
		{"missing output", `{"prompt_tokens":10}`, false, 10, 20, 0, 20, ledger.TokenUsageSourceMixed},
		{"empty stream usage", "{}", true, 3, 2, 3, 2, ledger.TokenUsageSourceEstimate},
		{"stream input only", `{"prompt_tokens":10}`, true, 10, 2, 0, 2, ledger.TokenUsageSourceMixed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, 10_000)
			defer f.close()
			at := time.Now().UTC().Add(-time.Hour)
			f.service.pricing = &fakePricePinStore{price: domain.DeploymentPriceVersion{
				ID: "price_gateway", DeploymentID: "dep_target_1", Version: 1, Revision: 1,
				BillingMode: domain.BillingModeMetered, Currency: "USD", FormulaVersion: domain.PriceFormulaUSDTokensV1,
				InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 2_000_000,
				EffectiveFrom: at, CreatedAt: at, CreatedBy: "test",
				Source: domain.PriceSource{Type: domain.PriceSourceManual, Assurance: domain.PriceAssuranceAsserted, ReceivedAt: at,
					ContentSHA256: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Reference: "test", AssertedWithoutArchive: true},
			}}
			var counters *openaiapi.Usage
			if err := json.Unmarshal([]byte(tc.raw), &counters); err != nil {
				t.Fatal(err)
			}
			req := chatRequest()
			req.Stream = tc.stream
			var err error
			if tc.stream {
				f.adapter.streamUsage = counters
				err = f.service.ChatStream(context.Background(), f.plaintext, req, func(openaiapi.ChatCompletionResponse) error { return nil })
			} else {
				f.adapter.response.Usage = counters
				_, err = f.service.Chat(context.Background(), f.plaintext, req)
			}
			if err != nil {
				t.Fatal(err)
			}
			aggregate := newUsageAggregateForTest(t)
			var lease, settled ledger.Event
			if _, err = f.log.Replay(ledger.Watermark{}, func(r ledger.Record) error {
				switch r.Event.Kind {
				case ledger.EventReservationCreated:
					lease = r.Event
				case ledger.EventAttemptSettled:
					settled = r.Event
				}
				return aggregate.Apply(r)
			}); err != nil {
				t.Fatal(err)
			}
			if lease.PreparedInputTokens != 3 || lease.PreparedOutputTokens != 20 || lease.ReservationMicrosUSD == nil || *lease.ReservationMicrosUSD != 43 {
				t.Fatalf("unexpected reservation: %+v", lease)
			}
			cost := tc.in + 2*tc.out
			estimatedCost := int64(0)
			if tc.estimatedIn+tc.estimatedOut > 0 {
				estimatedCost = cost
			}
			if settled.CommittedMicrosUSD == nil || *settled.CommittedMicrosUSD != cost || settled.InputCostMicrosUSD != tc.in || settled.OutputCostMicrosUSD != 2*tc.out ||
				settled.TokenUsageSource != tc.source || settled.CostEstimated != (estimatedCost > 0) {
				t.Fatalf("unexpected settlement: %+v", settled)
			}
			d, err := aggregate.Dashboard(settled.OccurredAt, usage.Period{ID: settled.PeriodID, TimezoneVersion: settled.PeriodTimezoneVersion})
			if err != nil || len(d.Hourly) != 1 {
				t.Fatalf("hourly=%v err=%v", d.Hourly, err)
			}
			for _, b := range []usage.Bucket{d.Today, d.Hourly[0]} {
				if b.InputTokens != tc.in || b.OutputTokens != tc.out || b.EstimatedInputTokens != tc.estimatedIn || b.EstimatedOutputTokens != tc.estimatedOut || b.CostMicrosUSD != cost || b.EstimatedCostMicrosUSD != estimatedCost {
					t.Fatalf("unexpected dashboard: %+v", b)
				}
			}
		})
	}
}

func TestResponsesUsageEvidence(t *testing.T) {
	target := provider.Target{InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 2_000_000}
	for _, tc := range []struct {
		raw       string
		in, out   int64
		estimated bool
	}{
		{`{}`, 3, 20, true},
		{`{"input_tokens":10,"total_tokens":15}`, 10, 5, false},
		{`{"input_tokens":10,"output_tokens":null}`, 10, 20, true},
		{`{"output_tokens":5}`, 3, 5, true},
		{`{"input_tokens":10,"output_tokens":0}`, 10, 0, false},
		{`{"input_tokens":10,"total_tokens":8}`, 10, 20, true},
		{`{"total_tokens":35}`, 15, 20, true},
	} {
		var wire openaiapi.ResponseUsage
		if err := json.Unmarshal([]byte(tc.raw), &wire); err != nil {
			t.Fatal(err)
		}
		u := openaiwire.DecodeResponseUsage(&wire)
		for _, got := range []*semantic.Usage{u, decodeBatchUsage([]byte(tc.raw))} {
			settlement := settlementForResult(semantic.GenerateResult{Usage: got}, nil, 3, 20, target, 43)
			if settlement.ProviderInputTokens != tc.in || settlement.ProviderOutputTokens != tc.out || settlement.CostEstimated != tc.estimated || settlement.CommittedMicrosUSD != tc.in+2*tc.out {
				t.Errorf("%s: %+v", tc.raw, settlement)
			}
		}
	}
}

func TestEmbeddingUsageEvidence(t *testing.T) {
	target := provider.Target{InputMicrosPerMillion: 1_000_000, OrdinaryInputEstimate: true}
	for _, tc := range []struct {
		raw       string
		input     int64
		estimated bool
	}{
		{`{}`, 9, true},
		{`{"prompt_tokens":0}`, 0, false},
		{`{"prompt_tokens":5}`, 5, false},
		{`{"total_tokens":6}`, 6, false},
	} {
		got := embeddingSettlement(semantic.EmbeddingResult{Usage: decodeBatchUsage([]byte(tc.raw))}, nil, 9, target, 9)
		if got.ProviderInputTokens != tc.input || got.ProviderOutputTokens != 0 || got.CommittedMicrosUSD != tc.input || got.CostEstimated != tc.estimated || got.TokenEstimated != tc.estimated {
			t.Errorf("%s: %+v", tc.raw, got)
		}
	}
}

func TestUsageSubsetsExhaustReportedTotal(t *testing.T) {
	u := decodeBatchUsage([]byte(`{"total_tokens":5,"input_tokens_details":{"cached_tokens":4},"output_tokens_details":{"reasoning_tokens":1}}`))
	target := provider.Target{InputMicrosPerMillion: 1_000_000, CachedInputMicrosPerMillion: 250_000, OutputMicrosPerMillion: 2_000_000}
	got := settlementForResult(semantic.GenerateResult{Usage: u}, nil, 3, 20, target, 43)
	if got.CostEstimated || got.ProviderInputTokens != 4 || got.ProviderCachedInputTokens != 4 || got.ProviderOutputTokens != 1 || got.ProviderReasoningTokens != 1 || got.CommittedMicrosUSD != 3 {
		t.Fatalf("cache and reasoning should partition the total: %+v", got)
	}
}

func TestCandidateReservationAndMissingUsage(t *testing.T) {
	f := newFixture(t, 10000)
	defer f.close()
	req := chatRequest()
	req.N = new(3)
	f.adapter.response.Usage = nil
	f.adapter.response.Choices = nil
	for i := range *req.N {
		f.adapter.response.Choices = append(f.adapter.response.Choices, openaiapi.Choice{Index: i, Message: &openaiapi.Message{Role: "assistant", Content: openaiapi.TextContent("hello")}})
	}
	if _, err := f.service.Chat(context.Background(), f.plaintext, req); err != nil {
		t.Fatal(err)
	}
	var reserved, charged int64
	_, err := f.log.Replay(ledger.Watermark{}, func(record ledger.Record) error {
		e := record.Event
		switch e.Kind {
		case ledger.EventReservationCreated:
			reserved += *e.ReservationMicrosUSD
		case ledger.EventAttemptSettled:
			charged += *e.CommittedMicrosUSD
			if e.ProviderOutputTokens != 60 || !e.TokenEstimated {
				t.Errorf("usage=%+v", e)
			}
		}
		return nil
	})
	if err != nil || reserved != 123 || charged != 123 {
		t.Fatalf("reserved=%d committed=%d err=%v", reserved, charged, err)
	}
	if _, err := requestedOutputTokens(semantic.GenerateRequest{Candidates: new(3), CompletionTokenLimit: new(maxAccountableTokens)}, 0); err == nil {
		t.Fatal("candidate overflow accepted")
	}
}

func TestMixedRatesAndCounterConflicts(t *testing.T) {
	target := provider.Target{InputMicrosPerMillion: 1_000_000, CacheWriteMicrosPerMillion: 3_000_000, OutputMicrosPerMillion: 2_000_000}
	for _, tc := range []struct {
		raw                 string
		input, output, cost int64
		estimated           bool
	}{
		{`{"completion_tokens":2}`, 3, 2, 13, true},
		{`{"input_tokens":null,"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}`, 10, 2, 14, false},
		{`{"input_tokens_details":{},"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}`, 10, 2, 14, false},
		{`{"total_tokens":15,"prompt_tokens":10,"completion_tokens":0}`, 10, 5, 20, true},
		{`{"prompt_tokens":10,"completion_tokens":2,"completion_tokens_details":{"reasoning_tokens":10}}`, 10, 10, 30, true},
	} {
		u := decodeBatchUsage([]byte(tc.raw))
		e := settlementForResult(semantic.GenerateResult{Usage: u}, nil, 3, 20, target, 49)
		if e.ProviderInputTokens != tc.input || e.ProviderOutputTokens != tc.output || e.CommittedMicrosUSD != tc.cost || e.CostEstimated != tc.estimated {
			t.Errorf("%s: %+v", tc.raw, e)
		}
	}
}

func TestLocalEmbeddingUsageRetainedAfterPartialFailure(t *testing.T) {
	target := provider.Target{InputMicrosPerMillion: 1_000_000, OrdinaryInputEstimate: true}
	partial := &provider.Error{Class: provider.ErrorRateLimit, Ambiguous: true}
	u := &semantic.Usage{InputTokens: 3, TotalTokens: 3, Source: semantic.UsageLocallyEstimated}
	got := embeddingSettlement(semantic.EmbeddingResult{Usage: u}, partial, 9, target, 9)
	if got.ProviderInputTokens != 3 || got.CommittedMicrosUSD != 3 || !got.TokenEstimated || !got.CostEstimated || retryable(partial) {
		t.Fatalf("partial embedding %+v", got)
	}
}

// Exercise presence independently from value on both wire formats. Input
// costs 1, estimated input 3 and output 2 micro-USD per token. Compute
// prices directly so a shared error in the pricing helpers cannot cancel.
func TestUsagePresenceAndRateMatrix(t *testing.T) {
	target := provider.Target{InputMicrosPerMillion: 1_000_000, CacheWriteMicrosPerMillion: 3_000_000, OutputMicrosPerMillion: 2_000_000}
	for _, names := range [][3]string{{"prompt_tokens", "completion_tokens", "total_tokens"}, {"input_tokens", "output_tokens", "total_tokens"}} {
		for input := range int64(17) {
			for output := range int64(17) {
				total := input + output
				for mask := range 8 {
					counters := map[string]int64{}
					for index, value := range []int64{input, output, total} {
						if mask&(1<<index) != 0 {
							counters[names[index]] = value
						}
					}
					raw, err := json.Marshal(counters)
					if err != nil {
						t.Fatal(err)
					}
					usage := decodeBatchUsage(raw)
					for _, prompt := range []int64{3, 7} {
						for _, limit := range []int64{2, 20} {
							got := settlementForResult(semantic.GenerateResult{Usage: usage}, nil, prompt, limit, target, 3*prompt+2*limit)
							in, out := input, output
							estimatedIn := int64(0)
							switch mask {
							case 0:
								in, out, estimatedIn = prompt, limit, prompt
							case 1:
								out = limit
							case 2:
								in, estimatedIn = prompt, prompt
							case 4:
								// Only the total is known. At most limit tokens can be output.
								in = max(min(prompt, total), total-limit)
								out, estimatedIn = total-in, in
							}
							if got.ProviderInputTokens != in || got.ProviderOutputTokens != out || got.CommittedMicrosUSD != in+2*estimatedIn+2*out {
								t.Fatalf("wire=%s bounds=%d/%d got=%+v", raw, prompt, limit, got)
							}
						}
					}
				}
			}
		}
	}
}
