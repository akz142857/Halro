package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	openaiadapter "github.com/akz142857/Halro/internal/provider/openai"
)

type outputLimitCapture struct {
	calls    int
	wire     map[string]json.RawMessage
	reported int64
}

// Capture the final JSON after both the semantic bridge and the profile's wire
// conversion. A limit present only in the reservation does not bound generation.
func captureOutputLimits(t *testing.T, f fixture, profile domain.ProviderProfileID, modelLimit int64) *outputLimitCapture {
	t.Helper()
	capture := &outputLimitCapture{reported: 5}
	client := &http.Client{Transport: acceptedResponseTransport(func(req *http.Request) (*http.Response, error) {
		capture.calls++
		var wire map[string]json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&wire); err != nil {
			t.Fatal(err)
		}
		capture.wire = wire
		mime := "application/json"
		body := fmt.Sprintf(`{"id":"chat_1","model":"provider-model","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":%d,"total_tokens":%d}}`, capture.reported, 10+capture.reported)
		if profile == domain.ProfileOpenAIResponses {
			body = `{"id":"resp_1","model":"provider-model","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}`
		} else if string(wire["stream"]) == "true" {
			mime = "text/event-stream"
			body = "data: " + `{"id":"chunk_1","model":"provider-model","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}` + "\n\ndata: [DONE]\n\n"
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	endpoint, _ := url.Parse("https://provider.example")
	manifest, ok := provider.BuiltinProfile(profile)
	if !ok {
		t.Fatal("unknown profile")
	}
	caps := provider.Capabilities{Chat: true, Streaming: true, StreamUsage: true, Reasoning: true, MaxOutputTokens: modelLimit}
	adapter, err := openaiadapter.NewWithOptions(openaiadapter.Options{
		Endpoint: endpoint, APIKey: []byte("fixture"), Client: client,
		ProviderType: string(manifest.ProviderType), ProfileID: profile, Capabilities: caps,
		Responses: profile == domain.ProfileOpenAIResponses,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adapter.Close)
	bridge, err := provider.NewLegacyAdapterBridge(adapter, manifest, domain.EvidenceForCapabilities(caps, domain.EvidenceDeclared))
	if err != nil {
		t.Fatal(err)
	}
	registry := provider.NewRegistry()
	if err := registry.Register(provider.Target{
		ID: "target_limit", DeploymentID: "dep_limit", PublicModel: "chat", ProviderModel: "provider-model",
		Adapter: bridge, Capabilities: caps, InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 2_000_000,
	}); err != nil {
		t.Fatal(err)
	}
	f.registry.Replace(registry)
	return capture
}

func checkOutputReservation(t *testing.T, f fixture, output, reported int64) {
	t.Helper()
	checkUnaryReplay(t, f, "success")
	_, err := f.log.Replay(ledger.Watermark{}, func(record ledger.Record) error {
		e := record.Event
		switch e.Kind {
		case ledger.EventReservationCreated:
			if e.PreparedOutputTokens != output || e.ReservationMicrosUSD == nil || *e.ReservationMicrosUSD != 3+2*output || (f.service.pricing != nil && e.PriceSnapshot == nil) {
				t.Errorf("expected reservation of %d for %d output tokens, got %+v", 3+2*output, output, e)
			}
		case ledger.EventAttemptSettled:
			if e.ProviderOutputTokens != reported || e.CommittedMicrosUSD == nil || *e.CommittedMicrosUSD != 10+2*reported || e.CostEstimated {
				t.Errorf("expected settlement of %d for %d output tokens, got %+v", 10+2*reported, reported, e)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestProjectOutputLimitOnWire(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		limit                 int64
		extra                 string
		maxTokens, completion string
		total                 int64
	}{
		{"below_default", 512, "", "", "512", 512},
		{"just_below", 1023, "", "", "1023", 1023},
		{"boundary", 1024, "", "", "1024", 1024},
		{"above_default", 2048, "", "", "2048", 2048},
		{"no_project_limit", 0, "", "", "", 1024},
		{"explicit_completion", 512, `,"max_completion_tokens":256`, "", "256", 256},
		{"explicit_visible", 512, `,"max_tokens":256`, "256", "", 256},
		{"completion_exceeds_limit", 512, `,"max_completion_tokens":513`, "", "", 0},
		{"visible_exceeds_limit", 512, `,"max_tokens":513`, "", "", 0},
		{"stream", 512, `,"stream":true`, "", "512", 512},
		{"per_candidate", 512, `,"n":3`, "", "512", 1536},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixtureShaped(t, 5000, ledger.Options{}, nil, func(p *domain.Project) { p.MaxOutputTokens = tc.limit }, nil)
			defer f.close()
			capture := captureOutputLimits(t, f, domain.ProfileOpenAIChatEmbeddings, tc.limit)
			body := fmt.Sprintf(`{"model":"chat","messages":[{"role":"user","content":"hello"}]%s}`, tc.extra)
			request, err := openaiapi.DecodeChatCompletionRequest(json.NewDecoder(strings.NewReader(body)))
			if err != nil {
				t.Fatal(err)
			}
			if request.Stream {
				err = f.service.ChatStream(t.Context(), f.plaintext, request, func(openaiapi.ChatCompletionResponse) error { return nil })
			} else {
				_, err = f.service.Chat(t.Context(), f.plaintext, request)
			}
			if tc.total == 0 {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "token_limit_exceeded" || capture.calls != 0 || f.log.Stats().Records != 0 {
					t.Fatalf("err=%v calls=%d records=%d", err, capture.calls, f.log.Stats().Records)
				}
				return
			}
			if err != nil || capture.calls != 1 {
				t.Fatalf("err=%v calls=%d", err, capture.calls)
			}
			wire := capture.wire
			if string(wire["max_tokens"]) != tc.maxTokens || string(wire["max_completion_tokens"]) != tc.completion {
				t.Errorf("max_tokens=%s max_completion_tokens=%s, want %q %q", wire["max_tokens"], wire["max_completion_tokens"], tc.maxTokens, tc.completion)
			}
			if request.N != nil && string(wire["n"]) != "3" {
				t.Errorf("n=%s", wire["n"])
			}
			checkOutputReservation(t, f, tc.total, 5)
		})
	}
}

func TestProjectOutputLimitDeferred(t *testing.T) {
	f := newDeferredFixtureWith(t, func(p *domain.Project) { p.MaxOutputTokens = 512 })
	capture := captureOutputLimits(t, f.fixture, domain.ProfileOpenAIResponses, 512)
	queued := f.submit(t, "bounded")
	if capture.calls != 0 || f.log.Stats().Records != 0 {
		t.Fatal("submission dispatched or reserved")
	}
	// A queued request retains the caller's omission. The current Project
	// ceiling applies when the pinned deployment is actually dispatched.
	f.project.MaxOutputTokens = 256
	if err := f.service.auth.Refresh(t.Context(), source{keys: []domain.GatewayKey{f.key}, projects: []domain.Project{f.project}}); err != nil {
		t.Fatal(err)
	}
	f.runOnce(t)
	record := f.record(t, queued.ID)
	if record.Status != domain.DeferredCompleted || capture.calls != 1 || string(capture.wire["max_output_tokens"]) != "256" {
		t.Fatalf("status=%s, calls=%d, expected one bounded response", record.Status, capture.calls)
	}
	checkOutputReservation(t, f.fixture, 256, 5)
}

func TestProjectOutputLimitUsesProfileContract(t *testing.T) {
	f := newFixture(t, 5000)
	defer f.close()
	capture := captureOutputLimits(t, f, domain.ProfileDeepSeekChat, 0)
	req := chatRequest()
	req.MaxCompletionTokens = nil
	req.ReasoningEffort = "high"
	_, err := f.service.Chat(t.Context(), f.plaintext, req)
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "unsupported_feature" || !strings.Contains(refusal.Message, "max_completion_tokens") || capture.calls != 0 || f.log.Stats().Records != 0 {
		t.Fatalf("unrepresentable completion limit: err=%v calls=%d records=%d", err, capture.calls, f.log.Stats().Records)
	}
	req.ReasoningEffort = ""
	_, err = f.service.Chat(t.Context(), f.plaintext, req)
	if err != nil || capture.calls != 1 || string(capture.wire["max_tokens"]) != "100" || capture.wire["max_completion_tokens"] != nil {
		t.Fatalf("expected one bounded DeepSeek call, err=%v calls=%d", err, capture.calls)
	}
	checkOutputReservation(t, f, 100, 5)
}

func TestProjectOutputLimitPreservesActualUsageAndCallerFingerprint(t *testing.T) {
	f := newDeferredFixtureWith(t, func(p *domain.Project) {
		p.MaxOutputTokens, p.DailyBudgetMicrosUSD = 1024, 5000
	})
	at := time.Now().UTC().Add(-time.Hour)
	f.service.pricing = &fakePricePinStore{price: domain.DeploymentPriceVersion{
		ID: "price_limit", DeploymentID: "dep_limit", Version: 1, Revision: 1,
		BillingMode: domain.BillingModeMetered, Currency: "USD", FormulaVersion: domain.PriceFormulaUSDTokensV1,
		InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 2_000_000,
		EffectiveFrom: at, CreatedAt: at, CreatedBy: "test",
		Source: domain.PriceSource{Type: domain.PriceSourceManual, Assurance: domain.PriceAssuranceAsserted,
			ReceivedAt: at, Reference: "test prices", AssertedWithoutArchive: true},
	}}
	capture := captureOutputLimits(t, f.fixture, domain.ProfileOpenAIChatEmbeddings, 0)
	// Even a provider that ignores the bound must be accounted for in full.
	capture.reported = 4096
	req := chatRequest()
	req.MaxCompletionTokens = nil
	ctx := keyed("caller-omitted-limit")
	if _, err := f.service.Chat(ctx, f.plaintext, req); err != nil {
		t.Fatal(err)
	}
	if string(capture.wire["max_completion_tokens"]) != "1024" {
		t.Fatal("missing Project limit")
	}
	f.project.MaxOutputTokens = 512
	if err := f.service.auth.Refresh(t.Context(), source{keys: []domain.GatewayKey{f.key}, projects: []domain.Project{f.project}}); err != nil {
		t.Fatal(err)
	}
	_, err := f.service.Chat(ctx, f.plaintext, req)
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "idempotency_completed" || capture.calls != 1 {
		t.Fatalf("repeat after Project change: err=%v calls=%d", err, capture.calls)
	}
	checkOutputReservation(t, f.fixture, 1024, 4096)
}
