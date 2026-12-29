package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/anthropicapi"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/semantic"
)

func newTestAdapter(t *testing.T, handler http.HandlerFunc) *Adapter {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	endpoint, _ := url.Parse(server.URL)
	authorizer, err := provider.NewStaticHeaderAuthorizer(domain.CredentialAnthropicAPIKey, "x-api-key", "", []byte("provider-secret"), "Authorization")
	if err != nil {
		var classified *provider.Error
		if errors.As(err, &classified) {
			t.Fatalf("%v: %v", err, classified.Cause)
		}
		t.Fatal(err)
	}
	adapter, err := New(Options{Endpoint: endpoint, Authorizer: authorizer, Client: server.Client(), Capabilities: provider.Capabilities{Chat: true, Streaming: true, Tools: true, Reasoning: true, StreamUsage: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adapter.Close)
	return adapter
}

func TestMessagesNativePreservesThinkingBlockOrderAndUsesProviderCredential(t *testing.T) {
	adapter := newTestAdapter(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("x-api-key") != "provider-secret" || request.Header.Get("anthropic-version") != anthropicapi.SupportedVersion {
			t.Errorf("unexpected headers: %v", request.Header)
		}
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Content []struct{ Type, Signature string } `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Model != "claude-provider" || len(body.Messages) == 0 || len(body.Messages[0].Content) < 2 || body.Messages[0].Content[0].Type != "thinking" || body.Messages[0].Content[0].Signature != "opaque-sig" || body.Messages[0].Content[1].Type != "tool_use" {
			t.Errorf("thinking round-trip changed: %#v", body)
		}
		writer.Header().Set("request-id", "req_provider")
		writer.Header().Set("content-type", "application/json")
		_, _ = writer.Write([]byte(`{"id":"msg_provider","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-provider","stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":4,"output_tokens":1}}`))
	})
	payload := []byte(`{"model":"public","max_tokens":32,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"hidden","signature":"opaque-sig"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]}`)
	result, err := adapter.MessagesNative(context.Background(), provider.NativeMessageCall{RequestID: "req_gateway", ProviderModel: "claude-provider", Version: anthropicapi.SupportedVersion, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	if result.ProviderRequestID != "req_provider" {
		t.Fatalf("request id=%q", result.ProviderRequestID)
	}
}

func TestBedrockMantleMessagesUsesNativePathAndAPIKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/anthropic/v1/messages" || request.Header.Get("x-api-key") != "bedrock-key" || request.Header.Get("Authorization") != "" || request.Header.Get("anthropic-version") != anthropicapi.SupportedVersion {
			t.Errorf("unexpected Mantle request: %s %#v", request.URL.Path, request.Header)
		}
		// Halro addresses the account's default Bedrock project, so no resource
		// header is sent — anthropic-workspace-id would select a non-default one.
		assertNoBedrockResourceHeaders(t, request.Header)
		var body map[string]json.RawMessage
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if string(body["model"]) != `"anthropic.claude-provider"` || !strings.Contains(string(body["messages"]), "opaque-sig") {
			t.Errorf("native payload changed: %s", body)
		}
		writer.Header().Set("content-type", "application/json")
		writer.Header().Set("x-amzn-requestid", "aws-request-1")
		_, _ = writer.Write([]byte(`{"id":"msg_provider","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"anthropic.claude-provider","stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":4,"output_tokens":1}}`))
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	authorizer, err := provider.NewStaticHeaderAuthorizer(domain.CredentialBedrockAPIKey, "x-api-key", "", []byte("bedrock-key"), "Authorization", "api-key")
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := New(Options{Endpoint: endpoint, Authorizer: authorizer, Client: server.Client(), ProviderType: string(domain.ProviderBedrock), CredentialScheme: domain.CredentialBedrockAPIKey, MessagesPath: "anthropic/v1/messages", Capabilities: provider.Capabilities{Chat: true, Tools: true, Reasoning: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	payload := []byte(`{"model":"public","max_tokens":32,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"hidden","signature":"opaque-sig"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]}]}`)
	result, err := adapter.MessagesNative(context.Background(), provider.NativeMessageCall{RequestID: "req", ProviderModel: "anthropic.claude-provider", Version: anthropicapi.SupportedVersion, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	if result.ProviderRequestID != "aws-request-1" {
		t.Fatalf("AWS request id=%q", result.ProviderRequestID)
	}
}

func TestMessagesNativeStreamValidatesAndPreservesEvents(t *testing.T) {
	adapter := newTestAdapter(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("content-type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude\",\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":2,\"output_tokens\":0}}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"opaque\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
	})
	payload := []byte(`{"model":"public","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	var types []string
	usage, err := adapter.MessagesNativeStream(context.Background(), provider.NativeMessageCall{RequestID: "req", ProviderModel: "claude", Version: anthropicapi.SupportedVersion, Payload: payload}, func(event anthropicapi.RawStreamEvent) error {
		types = append(types, event.Type)
		if event.Type == "content_block_delta" && !strings.Contains(string(event.Data), "opaque") {
			t.Fatal("signature delta changed")
		}
		return nil
	})
	if err != nil {
		var classified *provider.Error
		if errors.As(err, &classified) {
			t.Fatalf("%v: %v", err, classified.Cause)
		}
		t.Fatal(err)
	}
	if len(types) != 6 || usage == nil || usage.InputTokens != 2 || usage.OutputTokens != 1 {
		t.Fatalf("types=%v usage=%#v", types, usage)
	}
}

func TestAnthropicHTTPErrorClassification(t *testing.T) {
	adapter := newTestAdapter(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("request-id", "req_rate")
		writer.Header().Set("retry-after", "3")
		writer.WriteHeader(http.StatusTooManyRequests)
		_, _ = writer.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"},"request_id":"req_rate"}`))
	})
	_, err := adapter.MessagesNative(context.Background(), provider.NativeMessageCall{RequestID: "req", ProviderModel: "claude", Version: anthropicapi.SupportedVersion, Payload: []byte(`{"model":"public","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)})
	var classified *provider.Error
	if !errors.As(err, &classified) || classified.Class != provider.ErrorRateLimit || classified.ProviderCode != "rate_limit_error" || classified.RetryAfter.Seconds() != 3 {
		t.Fatalf("unexpected error: %#v", err)
	}
}

// This pins the fields that must survive to the provider and the two Halro
// overrides on top of them.
//
// It does not, on its own, discriminate the surgical rewrite from the struct
// round-trip it replaced: every field asserted here also survives the old path,
// because Tool and ContentBlock carry their own Raw. The rewrite matters for
// top-level fields the struct does not model, and today the decoder accepts
// none — so this test starts discriminating only once output_config and betas
// open that surface. Keeping it now means the regression is caught the moment
// they do.
func TestPreparePayloadRewritesOnlyModelAndStream(t *testing.T) {
	payload := []byte(`{"model":"public-alias","max_tokens":10,"stream":false,` +
		`"tools":[{"type":"computer_20251124","name":"computer","display_width_px":1024}],` +
		`"metadata":{"user_id":"tenant-42"},` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}`)
	out, err := preparePayload(provider.NativeMessageCall{Payload: payload, ProviderModel: "upstream-model"}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"display_width_px":1024`,
		`"cache_control":{"type":"ephemeral"}`,
		`"metadata":{"user_id":"tenant-42"}`,
		`"model":"upstream-model"`,
		`"stream":true`,
	} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("prepared payload lost %s: %s", want, out)
		}
	}
	if strings.Contains(string(out), "public-alias") {
		t.Fatalf("public alias leaked upstream: %s", out)
	}
}

// The two payloads that tell the surgical rewrite apart from the struct round
// trip it replaced. The round trip turned a string content into a one-element
// array — which is not valid Anthropic wire format — and dropped an empty
// stop_sequences to omitempty. Without these, the test above passes against
// either implementation and proves nothing.
func TestPreparePayloadPreservesShapesTheStructRoundTripDestroyed(t *testing.T) {
	payload := []byte(`{"model":"public-alias","max_tokens":10,"stop_sequences":[],"messages":[{"role":"user","content":"hi"}]}`)
	out, err := preparePayload(provider.NativeMessageCall{Payload: payload, ProviderModel: "upstream-model"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"content":"hi"`) {
		t.Fatalf("string content was rewritten into an array: %s", out)
	}
	if !strings.Contains(string(out), `"stop_sequences":[]`) {
		t.Fatalf("empty stop_sequences was dropped: %s", out)
	}
}

// count_tokens has no stream flag to own, and max_tokens is the caller's to
// send or omit — Anthropic decides about it, not Halro.
func TestPrepareCountTokensPayloadRewritesOnlyTheModel(t *testing.T) {
	payload := []byte(`{"model":"public-alias","messages":[{"role":"user","content":"hi"}]}`)
	out, err := prepareCountTokensPayload(provider.NativeMessageCall{Payload: payload, ProviderModel: "upstream-model"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"model":"upstream-model"`) || strings.Contains(string(out), `"stream"`) {
		t.Fatalf("unexpected count_tokens payload: %s", out)
	}
}

// The OpenAI-compatible surface reaches Anthropic through this path, and the
// current Claude models think by default. A request that leaves thinking
// unspecified comes back with signed thinking blocks that an OpenAI-shaped
// response has nowhere to keep, so the whole response is refused as malformed
// and the caller is charged for a 502. Asserting on the mapping alone would not
// have caught it: what matters is what leaves this adapter.
func TestPortableChatTellsAnthropicNotToThink(t *testing.T) {
	var thinking string
	adapter := newTestAdapter(t, func(writer http.ResponseWriter, request *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		thinking = string(body["thinking"])
		writer.Header().Set("content-type", "application/json")
		_, _ = writer.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],` +
			`"model":"claude-provider","stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":4,"output_tokens":1}}`))
	})
	_, err := adapter.Chat(context.Background(), provider.ChatCall{
		RequestID: "req", ProviderModel: "claude-provider",
		Request: openaiapi.ChatCompletionRequest{Model: "public", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if thinking != `{"type":"disabled"}` {
		t.Fatalf("thinking sent upstream=%q", thinking)
	}
}

// TestChatStreamTerminationUsesSemanticVocabulary pins the words the streaming
// bridge puts on a termination.
//
// The streaming decoder used to carry its own copy of the mapping, answering in
// OpenAI's wire vocabulary ("length", "tool_calls", "stop") while everything
// downstream reads semantic terminations. Nothing caught it because this path
// had no termination coverage at all: the same field was decoded twice, and only
// the non-streaming copy was ever asserted.
//
// The unknown case matters as much as the recognized ones. A stop_reason this
// build has never seen is not a turn that ended normally, and flattening it into
// "complete" is exactly what the non-streaming decoder was corrected not to do.
func TestChatStreamTerminationUsesSemanticVocabulary(t *testing.T) {
	for _, test := range []struct{ upstream, termination string }{
		{"end_turn", "complete"},
		{"max_tokens", "max_output"},
		{"tool_use", "tool_call"},
		{"refusal", "refusal"},
		{"model_invented_this", "unknown"},
	} {
		t.Run(test.upstream, func(t *testing.T) {
			adapter := newTestAdapter(t, func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("content-type", "text/event-stream")
				writer.WriteHeader(http.StatusOK)
				_, _ = writer.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude\",\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":2,\"output_tokens\":0}}}\n\n" +
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"" + test.upstream + "\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":1}}\n\n" +
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
			})
			var termination, native string
			if _, err := adapter.ChatStream(context.Background(), provider.ChatCall{
				RequestID: "req", ProviderModel: "claude",
				Request: openaiapi.ChatCompletionRequest{Model: "public", Stream: true, Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}},
			}, func(event semantic.Event) error {
				for _, output := range event.Outputs {
					if output.Termination != "" {
						termination, native = output.Termination, output.NativeTermination
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if termination != test.termination {
				t.Fatalf("termination=%q want %q", termination, test.termination)
			}
			if native != test.upstream {
				t.Fatalf("native termination=%q want %q", native, test.upstream)
			}
		})
	}
}

// Anthropic answers every refused request with one type, so a refusal here can
// never attribute itself to the field that caused it. Reporting it as
// unattributed is the whole point: a model that does not exist and an
// unsupported tool block arrive identically.
func TestAnthropicBadRequestRefusalIsUnattributed(t *testing.T) {
	adapter := newTestAdapter(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = writer.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"tools: unsupported for this model"}}`))
	})
	_, err := adapter.MessagesNative(context.Background(), provider.NativeMessageCall{RequestID: "req", ProviderModel: "claude", Version: anthropicapi.SupportedVersion, Payload: []byte(`{"model":"public","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)})
	var classified *provider.Error
	if !errors.As(err, &classified) || classified.Class != provider.ErrorBadRequest || classified.Refusal != provider.RefusalInvalid {
		t.Fatalf("unexpected error: %#v", classified)
	}
	if classified.ProviderCode != "invalid_request_error" {
		t.Fatalf("refusal identifier lost: %q", classified.ProviderCode)
	}

	unauthorized := newTestAdapter(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusUnauthorized)
		_, _ = writer.Write([]byte(`{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`))
	})
	_, err = unauthorized.MessagesNative(context.Background(), provider.NativeMessageCall{RequestID: "req", ProviderModel: "claude", Version: anthropicapi.SupportedVersion, Payload: []byte(`{"model":"public","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)})
	if !errors.As(err, &classified) || classified.Refusal != provider.RefusalNone {
		t.Fatalf("a rejected credential carried a refusal kind: %#v", classified)
	}
}

// The verdict a probe records, end to end: the adapter maps Anthropic's refusal
// onto the normalized kind, and the detector turns that into a capability
// answer. The two halves are worth testing joined, because each is convincing
// on its own while the pair is what contract v3 actually claims — before it,
// every refused probe on this family recorded "inconclusive".
func TestAnthropicRefusalBecomesAnUnsupportedVerdictOnlyForADependentProbe(t *testing.T) {
	adapter := newTestAdapter(t, func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = writer.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"tools: unsupported for this model"}}`))
	})
	manifest, ok := provider.BuiltinProfile(domain.ProfileAnthropicMessages)
	if !ok {
		t.Fatal("profile missing")
	}
	capabilities := domain.DefaultProviderCapabilitiesForProfile(domain.ProviderAnthropic, domain.ProfileAnthropicMessages)
	bridge, err := provider.NewLegacyAdapterBridge(adapter, manifest, domain.EvidenceForCapabilities(capabilities, domain.EvidenceDeclared))
	if err != nil {
		t.Fatal(err)
	}
	target := provider.ModelCapabilityDetectionTarget{ProviderModel: "claude", BindingID: "binding", ProfileID: manifest.ID, RiskTier: "safe_automatic"}

	dependent := bridge.DetectCapability(context.Background(), target,
		provider.CapabilityProbe{Capability: "tools", Kind: "tool_call", DependsOn: []string{"chat"}, MaxOutputTokens: 16})
	if dependent.Status != domain.ProbeUnsupported {
		t.Fatalf("dependent probe recorded %s, want unsupported: %#v", dependent.Status, dependent)
	}

	// The same refusal, with nothing establishing that the rest of the request
	// was good. Anthropic answers a nonexistent model with this exact type, so
	// the only honest verdict is that nothing was established.
	root := bridge.DetectCapability(context.Background(), target,
		provider.CapabilityProbe{Capability: "chat", Kind: "minimal_chat", MaxOutputTokens: 16})
	if root.Status != domain.ProbeInconclusive {
		t.Fatalf("baseline probe recorded %s, want inconclusive: %#v", root.Status, root)
	}
}

func TestMessagesCurrentVersionReachesUpstreamUnchanged(t *testing.T) {
	adapter := newTestAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(anthropicapi.VersionHeader) != anthropicapi.CurrentVersion {
			t.Fatal("API version changed")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg1","type":"message","role":"assistant","model":"claude-provider","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
	})
	payload := json.RawMessage(`{"model":"public","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	_, err := adapter.MessagesNative(context.Background(), provider.NativeMessageCall{ProviderModel: "claude-provider", Version: anthropicapi.CurrentVersion, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCurrentVersionIsGatedBeforeUpstreamIO(t *testing.T) {
	adapter := newTestAdapter(t, func(w http.ResponseWriter, r *http.Request) { t.Error("invalid version contract reached upstream") })
	payload := json.RawMessage(`{"model":"public","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	for _, test := range []struct {
		provider, model string
		accepted        bool
	}{
		{string(domain.ProviderMiniMax), "MiniMax-M3", false},
		{string(domain.ProviderKimi), "kimi-k3", false},
		{string(domain.ProviderBedrock), "anthropic.claude-haiku-4-5", false},
		{string(domain.ProviderBedrock), "anthropic.claude-opus-4-7", true},
	} {
		adapter.providerType = test.provider
		_, err := adapter.requestTo(context.Background(), provider.NativeMessageCall{ProviderModel: test.model, Version: anthropicapi.CurrentVersion}, payload, false, "")
		if (err == nil) != test.accepted {
			t.Fatalf("%s/%s: %v", test.provider, test.model, err)
		}
	}
}

// Anthropic's hint goes through the shared rule: "0" is a one-second hint, and
// a Retry-After on an answer that is not "come back later" is no hint at all.
func TestAnthropicRetryAfterFollowsTheSharedRule(t *testing.T) {
	for _, test := range []struct {
		status int
		value  string
		want   time.Duration
	}{
		{http.StatusTooManyRequests, "0", time.Second},
		{529, "4", 4 * time.Second},
		{http.StatusInternalServerError, "30", 0},
	} {
		adapter := newTestAdapter(t, func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("retry-after", test.value)
			writer.WriteHeader(test.status)
			_, _ = writer.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"no"}}`))
		})
		_, err := adapter.MessagesNative(context.Background(), provider.NativeMessageCall{RequestID: "req", ProviderModel: "claude", Version: anthropicapi.SupportedVersion, Payload: []byte(`{"model":"public","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)})
		var classified *provider.Error
		if !errors.As(err, &classified) || classified.RetryAfter != test.want {
			t.Errorf("status %d Retry-After %q = %#v, want %v", test.status, test.value, err, test.want)
		}
	}
}

func TestPortableSignedThinkingIsRefusedBeforeProviderIO(t *testing.T) {
	adapter := newTestAdapter(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected provider call") })
	for _, model := range []string{"claude-fable-5-2", "claude-opus-5-5", "claude-sonnet-5-5"} {
		call := provider.ChatCall{ProviderModel: model, Request: openaiapi.ChatCompletionRequest{Model: "public", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}}}
		_, unary := adapter.Chat(context.Background(), call)
		call.Request.Stream = true
		_, stream := adapter.ChatStream(context.Background(), call, func(semantic.Event) error { return nil })
		for _, err := range []error{unary, stream} {
			var classified *provider.Error
			if !errors.As(err, &classified) || classified.Class != provider.ErrorBadRequest || classified.Cause == nil || !strings.Contains(classified.Cause.Error(), "native Messages") {
				t.Fatalf("%s: %v", model, err)
			}
		}
	}
}

func TestMessagesNativeStreamAcceptedFailureIsAmbiguous(t *testing.T) {
	const start = "event: message_start\n" + `data: {"type":"message_start","message":{"id":"msg_1","model":"claude","usage":{"input_tokens":12,"output_tokens":0}}}` + "\n\n"
	for _, tt := range []struct {
		name, body string
		wantEvents int
	}{
		{"EOF", "", 0},
		{"invalid JSON", "event: message_start\ndata: {\n\n", 0},
		{"missing message", "event: message_start\n" + `data: {"type":"message_start"}` + "\n\n", 0},
		{"null message", "event: message_start\n" + `data: {"type":"message_start","message":null}` + "\n\n", 0},
		{"early stop", "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", 0},
		{"truncated", start, 1},
		{"malformed after start", start + "event: message_delta\ndata: {\n\n", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			adapter := newTestAdapter(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tt.body))
			})
			call := provider.NativeMessageCall{RequestID: "req", ProviderModel: "claude", Version: anthropicapi.SupportedVersion,
				Payload: []byte(`{"model":"public","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)}
			events := 0
			usage, err := adapter.MessagesNativeStream(t.Context(), call, func(anthropicapi.RawStreamEvent) error {
				events++
				return nil
			})
			var failure *provider.Error
			if !errors.As(err, &failure) || !failure.Ambiguous || failure.Retryable || events != tt.wantEvents {
				t.Fatalf("events=%d failure=%+v", events, failure)
			}
			if events == 0 && usage != nil || events != 0 && (usage == nil || usage.InputTokens != 12 || !usage.OutputIncomplete) {
				t.Fatalf("usage=%+v", usage)
			}
		})
	}
}
