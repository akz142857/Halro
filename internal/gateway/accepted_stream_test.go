package gateway

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/provider/anthropic"
	"github.com/akz142857/Halro/internal/provider/bedrockmantle"
	openaiadapter "github.com/akz142857/Halro/internal/provider/openai"
	"github.com/akz142857/Halro/internal/routegate"
)

func streamPrimary(t *testing.T, profile domain.ProviderProfileID, transport http.RoundTripper) provider.Target {
	t.Helper()
	manifest, ok := provider.BuiltinProfile(profile)
	if !ok {
		t.Fatalf("unknown profile %s", profile)
	}
	caps := provider.Capabilities{Chat: true, Streaming: true, StreamUsage: true}
	client := &http.Client{Transport: transport}
	var adapter provider.Adapter
	var err error
	switch profile {
	case domain.ProfileOpenAIChatEmbeddings:
		endpoint, _ := url.Parse("https://provider.example")
		adapter, err = openaiadapter.New(endpoint, []byte("fixture"), client)
	case domain.ProfileBedrockMantleOpenAIResponses:
		endpoint, _ := url.Parse("https://bedrock-mantle.us-east-1.api.aws")
		auth, authErr := provider.NewStaticHeaderAuthorizer(domain.CredentialBedrockAPIKey, "Authorization", "Bearer ", []byte("fixture"), "api-key", "x-api-key")
		if authErr != nil {
			t.Fatal(authErr)
		}
		adapter, err = bedrockmantle.NewResponses(bedrockmantle.ResponsesOptions{Endpoint: endpoint, Authorizer: auth, Client: client, Capabilities: caps, OperationPathPrefix: "openai/v1"})
	case domain.ProfileAnthropicMessages:
		endpoint, _ := url.Parse("https://provider.example")
		auth, authErr := provider.NewStaticHeaderAuthorizer(domain.CredentialAnthropicAPIKey, "x-api-key", "", []byte("fixture"), "Authorization")
		if authErr != nil {
			t.Fatal(authErr)
		}
		adapter, err = anthropic.New(anthropic.Options{Endpoint: endpoint, Authorizer: auth, Client: client, Capabilities: caps, ProfileID: profile})
	default:
		t.Fatalf("no test adapter for %s", profile)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adapter.Close)
	bridge, err := provider.NewLegacyAdapterBridge(adapter, manifest, nil)
	if err != nil {
		t.Fatal(err)
	}
	return provider.Target{
		ID: "primary", DeploymentID: "dep_primary", PublicModel: "chat", ProviderModel: "provider-model",
		CredentialID: "cred_primary", CredentialRevision: 1,
		ProfileID: profile, AccessSurface: manifest.AccessSurface, Adapter: bridge, Capabilities: caps,
		InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 2_000_000,
	}
}

func TestAcceptedStreamSettlementAndFallback(t *testing.T) {
	const (
		mantle      = domain.ProfileBedrockMantleOpenAIResponses
		messages    = domain.ProfileAnthropicMessages
		chat        = domain.ProfileOpenAIChatEmbeddings
		first       = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"provider-model","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}` + "\n\n"
		last        = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"provider-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}` + "\n\n"
		done        = "data: [DONE]\n\n"
		created     = `data: {"type":"response.created","response":{"id":"resp_1","model":"provider-model"}}` + "\n\n"
		delta       = `data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n"
		completed   = `data: {"type":"response.completed","response":{"id":"resp_1","model":"provider-model","usage":{"input_tokens":12,"output_tokens":8,"total_tokens":20}}}` + "\n\n"
		start       = "event: message_start\n" + `data: {"type":"message_start","message":{"id":"msg_1","model":"provider-model","usage":{"input_tokens":12,"output_tokens":0}}}` + "\n\n"
		end         = "event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}` + "\n\n"
		stop        = "event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
		broken      = "event: message_start\ndata: {\n\n"
		streamError = "event: error\n" + `data: {"type":"error","error":{"type":"overloaded_error"}}` + "\n\n"
	)
	const (
		estimated   = "estimated"
		partial     = "partial"
		reported    = "reported"
		failed      = "failed before output"
		interrupted = "failed after output"
		success     = "success"
		refused     = "refused"
	)
	for _, tt := range []struct {
		name                  string
		profile               domain.ProviderProfileID
		body                  string
		wantInput, wantOutput int64
		usage, outcome        string
	}{
		{"openai empty", chat, "", 3, 20, estimated, failed},
		{"openai malformed", chat, broken, 3, 20, estimated, failed},
		{"openai done only", chat, done, 3, 20, estimated, failed},
		{"openai truncated", chat, first, 3, 20, estimated, failed},
		{"openai missing done", chat, first + last, 12, 8, reported, interrupted},
		{"openai complete", chat, first + last + done, 12, 8, reported, success},
		{"openai refused", chat, "{}", 0, 0, "", refused},
		{"mantle empty", mantle, "", 3, 20, estimated, failed},
		{"mantle malformed", mantle, broken, 3, 20, estimated, failed},
		{"mantle error", mantle, streamError, 3, 20, estimated, failed},
		{"mantle truncated", mantle, created, 3, 20, estimated, failed},
		{"mantle missing start", mantle, completed, 12, 8, reported, failed},
		{"mantle invalid counters", mantle, strings.Replace(completed, `12,"output_tokens":8,"total_tokens":20`, `0,"output_tokens":-1,"total_tokens":0`, 1), 3, 20, estimated, failed},
		{"mantle complete", mantle, created + delta + completed, 12, 8, reported, success},
		{"mantle refused", mantle, "{}", 0, 0, "", refused},
		{"anthropic empty", messages, "", 3, 20, estimated, failed},
		{"anthropic malformed", messages, broken, 3, 20, estimated, failed},
		{"anthropic invalid message", messages, "event: message_start\n" + `data: {"type":"message_start","message":{"id":1}}` + "\n\n", 3, 20, estimated, failed},
		{"anthropic error", messages, streamError, 3, 20, estimated, failed},
		{"anthropic truncated", messages, start, 12, 20, partial, failed},
		{"anthropic missing stop", messages, start + end, 12, 8, reported, interrupted},
		{"anthropic complete", messages, start + end + stop, 12, 8, reported, success},
		{"anthropic refused", messages, "{}", 0, 0, "", refused},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDeferredFixture(t)
			status, wantFallback := http.StatusOK, 0
			if tt.outcome == refused {
				status, wantFallback = http.StatusTooManyRequests, 1
			}
			ambiguous := tt.outcome == failed || tt.outcome == interrupted
			calls, chunks := 0, 0
			primary := streamPrimary(t, tt.profile, acceptedResponseTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				header := http.Header{"Content-Type": {"text/event-stream"}}
				if status == http.StatusTooManyRequests {
					header = http.Header{"Content-Type": {"application/json"}, "Retry-After": {"30"}}
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(tt.body)), Request: req}, nil
			}))
			registry := provider.NewRegistry()
			if err := registry.Register(primary); err != nil {
				t.Fatal(err)
			}
			if err := registry.Register(provider.Target{
				ID: "fallback", DeploymentID: "dep_fallback", PublicModel: "chat", ProviderModel: "provider-model",
				CredentialID: "cred_fallback", CredentialRevision: 1,
				Adapter: f.adapter, Priority: 1, Capabilities: primary.Capabilities,
				InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 2_000_000,
			}); err != nil {
				t.Fatal(err)
			}
			f.registry.Replace(registry)
			request := chatRequest()
			request.Stream = true
			send := func() error {
				return f.service.ChatStream(keyed("stream"), f.plaintext, request, func(openaiapi.ChatCompletionResponse) error {
					chunks++
					return nil
				})
			}
			err := send()
			events := settlementsInLog(t, f.log)
			if (err != nil) != ambiguous || calls != 1 || f.adapter.calls != wantFallback || len(events) != 1+wantFallback {
				t.Fatalf("err=%v primary=%d fallback=%d settlements=%d", err, calls, f.adapter.calls, len(events))
			}
			if (chunks == 0) != (tt.outcome == failed) {
				t.Fatalf("chunks=%d err=%v", chunks, err)
			}
			e := events[0]
			if e.Ambiguous != ambiguous || e.TokenEstimated != (tt.usage == estimated) || e.CostEstimated != (tt.usage == estimated || tt.usage == partial) ||
				tt.usage == partial && e.EstimatedOutputTokens != tt.wantOutput ||
				e.ProviderInputTokens != tt.wantInput || e.ProviderOutputTokens != tt.wantOutput ||
				*e.CommittedMicrosUSD != tt.wantInput+2*tt.wantOutput {
				t.Fatalf("primary settlement=%+v, cost=%d", e, *e.CommittedMicrosUSD)
			}
			if wantFallback == 1 {
				if *events[1].CommittedMicrosUSD != 20 || events[1].Ambiguous {
					t.Fatalf("fallback settlement=%+v", events[1])
				}
				if refusal, blocked := f.gate.Blocked(primary, f.service.now()); !blocked || refusal.Kind != routegate.RefusalRateLimited || refusal.RetryAfter <= 0 {
					t.Fatalf("missing primary backoff after 429: %+v", refusal)
				}
			}
			if ambiguous {
				var refusal *Error
				if err := send(); !errors.As(err, &refusal) || refusal.HTTPStatus != 409 || calls != 1 || f.adapter.calls != 0 || len(settlementsInLog(t, f.log)) != 1 {
					t.Fatalf("repeat err=%v primary=%d fallback=%d", err, calls, f.adapter.calls)
				}
			}
			if f.state.PendingReservations() != 0 || activeRequestsAfterReplay(t, f.log) != 0 {
				t.Fatal("stream left an open reservation or request")
			}
		})
	}
}
