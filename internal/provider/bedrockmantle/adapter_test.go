package bedrockmantle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	openaiwire "github.com/akz142857/Halro/internal/compatibility/openai"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/semantic"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func testAdapter(t *testing.T, transport http.RoundTripper) *ResponsesAdapter {
	t.Helper()
	endpoint, _ := url.Parse("https://bedrock-mantle.us-east-1.api.aws")
	authorizer, err := provider.NewStaticHeaderAuthorizer(domain.CredentialBedrockAPIKey, "Authorization", "Bearer ", []byte("bedrock-key"), "api-key", "x-api-key")
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := NewResponses(ResponsesOptions{Endpoint: endpoint, Authorizer: authorizer, Client: &http.Client{Transport: transport}, Capabilities: provider.Capabilities{Chat: true, Streaming: true, StreamUsage: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adapter.Close)
	return adapter
}

func TestValidateEndpointPinsRegionalMantleOrigin(t *testing.T) {
	for _, raw := range []string{
		"http://bedrock-mantle.us-east-1.api.aws",
		"https://bedrock-runtime.us-east-1.amazonaws.com",
		"https://bedrock-mantle.us-east-1.api.aws/v1",
		"https://bedrock-mantle.us-east-1.api.aws.evil.example",
	} {
		endpoint, _ := url.Parse(raw)
		if err := ValidateEndpoint(endpoint); err == nil {
			t.Fatalf("accepted unsafe endpoint %q", raw)
		}
	}
	endpoint, _ := url.Parse("https://bedrock-mantle.ap-southeast-1.api.aws")
	if err := ValidateEndpoint(endpoint); err != nil {
		t.Fatalf("rejected regional Mantle endpoint: %v", err)
	}
}

// The Responses profiles differ only in the route they address. Two models —
// openai.gpt-oss-20b and openai.gpt-oss-120b — answer on /v1/responses, and the
// eleven models on the second route answer on /openai/v1/responses; a request
// sent to the wrong one is refused with "isn't supported on this route", never
// silently served. The prefix therefore has to reach the request path, and the
// default has to stay the bare /v1 join.
func TestResponsesAdapterAddressesTheRouteTheProfileFixed(t *testing.T) {
	for _, test := range []struct {
		name, prefix, want string
	}{
		{name: "default route", prefix: "", want: "/v1/responses"},
		{name: "openai route", prefix: "openai/v1", want: "/openai/v1/responses"},
		{name: "slashes are trimmed", prefix: "/openai/v1/", want: "/openai/v1/responses"},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoint, _ := url.Parse("https://bedrock-mantle.us-east-1.api.aws")
			authorizer, err := provider.NewStaticHeaderAuthorizer(domain.CredentialBedrockAPIKey, "Authorization", "Bearer ", []byte("bedrock-key"), "api-key", "x-api-key")
			if err != nil {
				t.Fatal(err)
			}
			seen := ""
			transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
				seen = request.URL.Path
				body := `{"id":"resp_1","object":"response","created_at":7,"status":"completed","model":"openai.gpt-oss-20b","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hi","annotations":[],"logprobs":[]}]}],"usage":{"input_tokens":1,"input_tokens_details":{},"output_tokens":1,"output_tokens_details":{},"total_tokens":2}}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			adapter, err := NewResponses(ResponsesOptions{Endpoint: endpoint, Authorizer: authorizer, Client: &http.Client{Transport: transport}, Capabilities: provider.Capabilities{Chat: true}, OperationPathPrefix: test.prefix})
			if err != nil {
				t.Fatal(err)
			}
			defer adapter.Close()
			if _, err := adapter.Chat(context.Background(), provider.ChatCall{RequestID: "request_1", ProviderModel: "openai.gpt-oss-20b", Request: openaiapi.ChatCompletionRequest{Model: "public", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}}}); err != nil {
				t.Fatal(err)
			}
			if seen != test.want {
				t.Fatalf("request path is %q, want %q", seen, test.want)
			}
		})
	}
}

// The catalogue is not on the route the profile pins. Measured on a real Mantle
// account, 2026-08-25 (us-east-2): GET /v1/models is 200 while GET
// /openai/v1/models is 404. Following the operation prefix into discovery
// therefore 404'd both the model list and the connection test on every
// /openai/v1 profile, while inference on that route was fine.
func TestCatalogAndProbeStayOnV1WhileOperationsFollowTheProfileRoute(t *testing.T) {
	endpoint, _ := url.Parse("https://bedrock-mantle.us-east-1.api.aws")
	authorizer, err := provider.NewStaticHeaderAuthorizer(domain.CredentialBedrockAPIKey, "Authorization", "Bearer ", []byte("bedrock-key"), "api-key", "x-api-key")
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		seen = append(seen, request.URL.Path)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"object":"list","data":[{"id":"openai.gpt-5.5","owned_by":"openai"}]}`))}, nil
	})
	adapter, err := NewResponses(ResponsesOptions{Endpoint: endpoint, Authorizer: authorizer, Client: &http.Client{Transport: transport},
		Capabilities: provider.Capabilities{Chat: true}, OperationPathPrefix: "openai/v1"})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	if err := adapter.Probe(context.Background(), "openai.gpt-5.5"); err != nil {
		t.Fatal(err)
	}
	targets, err := adapter.ListInvocationTargets(context.Background(), domain.TargetQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].TargetID != "openai.gpt-5.5" {
		t.Fatalf("unexpected targets: %#v", targets)
	}
	for _, path := range seen {
		if path != "/v1/models" {
			t.Fatalf("discovery addressed %q, want /v1/models", path)
		}
	}
	if len(seen) != 2 {
		t.Fatalf("expected a probe and a catalog request, saw %v", seen)
	}
}

func TestResponsesAdapterUsesMantleWireAndDisablesStorage(t *testing.T) {
	adapter := testAdapter(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodPost || request.URL.Path != "/v1/responses" {
			t.Fatalf("unexpected operation %s %s", request.Method, request.URL.Path)
		}
		if request.Header.Get("Authorization") != "Bearer bedrock-key" || request.Header.Get("x-api-key") != "" {
			t.Fatalf("unexpected authorization headers: %#v", request.Header)
		}
		// Halro addresses the account's default Bedrock project, so OpenAI-Project
		// is never sent, and neither is the Anthropic protocol's spelling of the
		// same resource — this is an OpenAI-shaped request.
		for _, name := range []string{"OpenAI-Project", "OpenAI-Organization", "anthropic-workspace", "anthropic-workspace-id"} {
			if value := request.Header.Get(name); value != "" {
				t.Fatalf("%s was sent while Halro only supports the account default project: %q", name, value)
			}
		}
		var payload map[string]json.RawMessage
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if string(payload["store"]) != "false" || string(payload["model"]) != `"amazon.nova-pro"` {
			t.Fatalf("unsafe or unrouted payload: %s", payload)
		}
		body := `{"id":"resp_1","object":"response","created_at":7,"status":"completed","model":"amazon.nova-pro","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello","annotations":[],"logprobs":[]}]}],"usage":{"input_tokens":2,"input_tokens_details":{},"output_tokens":1,"output_tokens_details":{},"total_tokens":3}}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}, "x-amzn-requestid": []string{"aws-request-1"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	response, err := adapter.Chat(context.Background(), provider.ChatCall{RequestID: "request_1", ProviderModel: "amazon.nova-pro", Request: openaiapi.ChatCompletionRequest{Model: "public", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}}})
	if err != nil {
		t.Fatal(err)
	}
	if response.Model != "amazon.nova-pro" || len(response.Choices) != 1 || response.Choices[0].Message == nil || string(response.Choices[0].Message.Content) != `"hello"` || response.Usage == nil || response.Usage.TotalTokens != 3 {
		t.Fatalf("unexpected response: %#v", response)
	}
}

const mantleReasoningBody = `{
		"id":"resp_1","object":"response","created_at":7,"status":"completed",
		"model":"openai.gpt-5.6-sol",
		"output":[
			{"type":"reasoning","id":"rs_1","summary":[]},
			{"type":"message","id":"msg_1","role":"assistant","status":"completed",
			 "content":[{"type":"output_text","text":"hello"}]}
		],
		"usage":{"input_tokens":2,"output_tokens":4,"output_tokens_details":{"reasoning_tokens":3},"total_tokens":6}
	}`

func TestMantleReasoningThroughGeneration(t *testing.T) {
	adapter := testAdapter(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(mantleReasoningBody))}, nil
	}))
	adapter.operationPathPrefix = "openai/v1"
	profile, ok := provider.BuiltinProfile(domain.ProfileBedrockMantleOpenAIResponses)
	if !ok {
		t.Fatal("missing Mantle OpenAI Responses profile")
	}
	bridge, err := provider.NewLegacyAdapterBridge(adapter, profile, nil)
	if err != nil {
		t.Fatal(err)
	}
	op, ok := bridge.Operations().Resolve(provider.OperationChat)
	if !ok {
		t.Fatal("missing generation operation")
	}
	req := openaiapi.ResponseRequest{Model: "responses-sol", Input: json.RawMessage(`"hi"`)}
	canonical, err := openaiwire.DecodeResponseGenerate(req)
	if err != nil {
		t.Fatal(err)
	}
	result, err := op.(provider.GenerationAdapter).Generate(context.Background(), provider.GenerateCall{
		ProviderModel: "openai.gpt-5.6-sol", Request: canonical,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := openaiwire.RenderResponseResult(result, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "completed" || len(got.Output) != 1 || got.Output[0].Type != "message" || len(got.Output[0].Content) != 1 || got.Output[0].Content[0].Text != "hello" {
		t.Fatal("expected only the assistant answer for an empty reasoning summary")
	}
	if got.Usage == nil || got.Usage.TotalTokens != 6 || got.Usage.OutputTokensDetails.ReasoningTokens != 3 {
		t.Fatal("missing reasoning usage")
	}
}

func TestMantleOpenAIReasoningOutput(t *testing.T) {
	const body = mantleReasoningBody
	for _, tc := range []struct {
		name, prefix, payload, summary string
		wantMalformed                  bool
	}{
		{"OpenAI route", "openai/v1", body, "", false},
		{"summary and ciphertext", "openai/v1", strings.Replace(body, `"summary":[]`, `"summary":[{"type":"summary_text","text":"summary"}],"encrypted_content":"opaque"`, 1), "summary", false},
		{"replay state only", "openai/v1", `{"id":"resp_1","object":"response","created_at":7,"status":"completed","model":"openai.gpt-5.6-sol","output":[{"type":"reasoning","id":"rs_1","summary":[]}]}`, "", true},
		{"default route stays strict", "", body, "", true},
		{"invalid reasoning", "openai/v1", strings.Replace(body, `"summary":[]`, `"role":"user"`, 1), "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := testAdapter(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.payload))}, nil
			}))
			adapter.operationPathPrefix = tc.prefix
			got, err := adapter.Chat(context.Background(), provider.ChatCall{
				ProviderModel: "openai.gpt-5.6-sol",
				Request:       openaiapi.ChatCompletionRequest{Model: "responses-sol", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}},
			})
			if tc.wantMalformed {
				var classified *provider.Error
				if !errors.As(err, &classified) || classified.Class != provider.ErrorMalformed {
					t.Fatalf("expected malformed response, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Choices) != 1 || got.Choices[0].Message == nil {
				t.Fatal("missing answer")
			}
			msg := got.Choices[0].Message
			if string(msg.Content) != `"hello"` || msg.ReasoningContent != tc.summary || msg.EncryptedContent != "" {
				t.Fatal("expected a stateless answer without replay state")
			}
			if got.Usage == nil || got.Usage.TotalTokens != 6 || got.Usage.ReasoningTokens() != 3 {
				t.Fatalf("unexpected usage: %+v", got.Usage)
			}
		})
	}
}

func TestResponsesAdapterValidatesStreamLifecycleAndUsage(t *testing.T) {
	adapter := testAdapter(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Accept") != "text/event-stream" {
			t.Fatalf("stream accept header missing")
		}
		body := strings.Join([]string{
			`event: response.created`, `data: {"type":"response.created","response":{"id":"resp_1","object":"response","created_at":7,"status":"in_progress","model":"amazon.nova-pro","output":[]}}`, ``,
			`event: response.output_text.delta`, `data: {"type":"response.output_text.delta","delta":"hello"}`, ``,
			`event: response.completed`, `data: {"type":"response.completed","response":{"id":"resp_1","object":"response","created_at":7,"status":"completed","model":"amazon.nova-pro","output":[],"usage":{"input_tokens":2,"input_tokens_details":{"cache_write_tokens":2,"cache_write_tokens_details":{"ttl_30m_tokens":1,"ttl_12h_tokens":1}},"output_tokens":1,"output_tokens_details":{},"total_tokens":3}}}`, ``, ``,
		}, "\n")
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	var events []semantic.Event
	usage, err := adapter.ChatStream(context.Background(), provider.ChatCall{RequestID: "request_1", ProviderModel: "amazon.nova-pro", Request: openaiapi.ChatCompletionRequest{Model: "public", Stream: true, Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}}}, func(event semantic.Event) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[0].Outputs[0].Content[0].Text != "hello" || events[1].Outputs[0].Termination != "complete" || events[2].Kind != semantic.EventUsage || usage == nil || usage.TotalTokens != 3 || usage.CacheWritePromptTokens() != 2 || usage.CacheWriteLongTokens != 1 {
		t.Fatalf("unexpected stream events=%#v usage=%#v", events, usage)
	}
}

func TestResponsesTerminalUsageSurvivesDeliveryFailure(t *testing.T) {
	deliveryErr := errors.New("client disconnected")
	state := responseStreamState{
		started: true, id: "resp_1", model: "amazon.nova-pro",
		emit: func(semantic.Event) error { return deliveryErr },
	}
	var terminal openaiapi.ResponseStreamEvent
	if err := json.Unmarshal([]byte(`{"type":"response.completed","response":{"id":"resp_1","model":"amazon.nova-pro","status":"completed","usage":{"input_tokens":2,"input_tokens_details":{"cache_write_tokens":2,"cache_write_tokens_details":{"ttl_30m_tokens":1,"ttl_12h_tokens":1}},"output_tokens":1,"total_tokens":3}}}`), &terminal); err != nil {
		t.Fatal(err)
	}
	if err := state.accept(terminal); !errors.Is(err, deliveryErr) {
		t.Fatalf("terminal error=%v", err)
	}
	if usage := state.usage; usage == nil || usage.CacheWritePromptTokens() != 2 || usage.CacheWriteLongTokens != 1 {
		t.Fatalf("terminal delivery failure lost reported usage: %+v", usage)
	}
}

// Enumeration and claim production are separate jobs, and this route can only
// do the first: the OpenAI-shaped catalog carries an identifier and an owner,
// so any capability read off it would be a guess wearing declared evidence.
func TestResponsesAdapterEnumeratesWithoutClaimingAnything(t *testing.T) {
	var requested string
	adapter := testAdapter(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requested = request.URL.String()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"object":"list","data":[{"id":"openai.gpt-5.6-luna","owned_by":"openai"},{"id":"  ","owned_by":"x"},{"id":"moonshotai.kimi-k2.5"}]}`))}, nil
	}))
	discovery := adapter.InvocationTargetDiscovery()
	if !discovery.CanEnumerate || !discovery.CanDescribe || !discovery.CanVerify {
		t.Fatalf("discovery does not advertise enumeration: %#v", discovery)
	}
	targets, err := adapter.ListInvocationTargets(context.Background(), domain.TargetQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if requested != "https://bedrock-mantle.us-east-1.api.aws/v1/models" {
		t.Fatalf("catalog addressed %q", requested)
	}
	if len(targets) != 2 || targets[0].TargetID != "openai.gpt-5.6-luna" || targets[1].TargetID != "moonshotai.kimi-k2.5" {
		t.Fatalf("targets=%#v", targets)
	}
	for _, target := range targets {
		// No metadata means no metadata source. A target that claimed one would
		// let a downstream merge treat emptiness as an answer.
		if target.MetadataSource != domain.MetadataSourceNone {
			t.Fatalf("target %q claims a metadata source", target.TargetID)
		}
		if len(target.Metadata.InputModalities) != 0 || len(target.Metadata.OutputModalities) != 0 || len(target.Metadata.SupportedOperations) != 0 {
			t.Fatalf("target %q invented metadata: %#v", target.TargetID, target.Metadata)
		}
	}
	// The claim mapper is the thing that must not exist on this route.
	if _, ok := any(adapter).(provider.ProviderMetadataMapper); ok {
		t.Fatal("Mantle Responses claims capabilities it has no evidence for")
	}
}

func TestResponsesAdapterBoundsTheModelCatalog(t *testing.T) {
	entries := make([]string, maxCatalogEntries+1)
	for index := range entries {
		entries[index] = `{"id":"m` + strconv.Itoa(index) + `"}`
	}
	adapter := testAdapter(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"object":"list","data":[` + strings.Join(entries, ",") + `]}`))}, nil
	}))
	if _, err := adapter.ListInvocationTargets(context.Background(), domain.TargetQuery{}); err == nil {
		t.Fatal("an unbounded catalog was accepted")
	}
}

func TestResponsesAdapterMapsRetryableAWSFailure(t *testing.T) {
	adapter := testAdapter(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"2"}, "X-Amzn-Requestid": []string{"aws-request-2"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"quota"}}`))}, nil
	}))
	_, err := adapter.Chat(context.Background(), provider.ChatCall{RequestID: "request_1", ProviderModel: "model", Request: openaiapi.ChatCompletionRequest{Model: "public", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}}})
	providerErr, ok := err.(*provider.Error)
	if !ok || providerErr.Class != provider.ErrorRateLimit || !providerErr.Retryable || providerErr.RetryAfter != 2*time.Second || providerErr.ProviderRequestID != "aws-request-2" {
		t.Fatalf("unexpected provider error: %#v", err)
	}
}

// A Mantle Responses provider that names a project sends OpenAI-Project; one
// that does not sends no resource header and is served by the account default.
func TestResponsesAdapterRendersTheBedrockProject(t *testing.T) {
	for _, test := range []struct{ projectID, expected string }{
		{"proj_abc123", "proj_abc123"},
		{"", ""},
	} {
		var seen *http.Request
		endpoint, _ := url.Parse("https://bedrock-mantle.us-east-1.api.aws")
		authorizer, err := provider.NewStaticHeaderAuthorizer(domain.CredentialBedrockAPIKey, "Authorization", "Bearer ", []byte("bedrock-key"), "api-key", "x-api-key")
		if err != nil {
			t.Fatal(err)
		}
		adapter, err := NewResponses(ResponsesOptions{
			Endpoint: endpoint, Authorizer: authorizer,
			Client: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				seen = request
				if request.URL.Path == "/v1/responses" {
					if request.Header.Get("Accept") == "text/event-stream" {
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(strings.Join([]string{
							`event: response.created`, `data: {"type":"response.created","response":{"id":"resp_1","object":"response","created_at":7,"status":"in_progress","model":"amazon.nova-pro","output":[]}}`, ``,
							`event: response.completed`, `data: {"type":"response.completed","response":{"id":"resp_1","object":"response","created_at":7,"status":"completed","model":"amazon.nova-pro","output":[],"usage":{"input_tokens":2,"input_tokens_details":{},"output_tokens":1,"output_tokens_details":{},"total_tokens":3}}}`, ``, ``,
						}, "\n")))}, nil
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(
						`{"id":"resp_1","object":"response","created_at":7,"status":"completed","model":"amazon.nova-pro","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello","annotations":[],"logprobs":[]}]}],"usage":{"input_tokens":2,"input_tokens_details":{},"output_tokens":1,"output_tokens_details":{},"total_tokens":3}}`))}, nil
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"object":"list","data":[]}`))}, nil
			})},
			Capabilities:     provider.Capabilities{Chat: true},
			BedrockProjectID: test.projectID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adapter.Probe(context.Background(), "openai.gpt-test"); err != nil {
			t.Fatalf("project %q: %v", test.projectID, err)
		}
		if got := seen.Header.Get("OpenAI-Project"); got != test.expected {
			t.Fatalf("project %q rendered OpenAI-Project=%q", test.projectID, got)
		}
		if seen.Header.Get("anthropic-workspace") != "" || seen.Header.Get("anthropic-workspace-id") != "" {
			t.Fatalf("project %q leaked a foreign resource header: %v", test.projectID, seen.Header)
		}
		if seen.Header.Get("Authorization") != "Bearer bedrock-key" {
			t.Fatalf("project %q disturbed the credential header: %v", test.projectID, seen.Header)
		}
		// The probe is a metadata read. Every billed request goes out through the
		// data plane instead, and it is the data plane whose requests have to be
		// associated with the project — a header the probe sends and inference
		// does not would put the spend on the account default.
		chatRequest := provider.ChatCall{
			RequestID: "request_1", ProviderModel: "amazon.nova-pro",
			Request: openaiapi.ChatCompletionRequest{
				Model: "public", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}},
			},
		}
		seen = nil
		if _, err := adapter.Chat(context.Background(), chatRequest); err != nil {
			t.Fatalf("project %q: chat: %v", test.projectID, err)
		}
		if seen == nil || seen.URL.Path != "/v1/responses" {
			t.Fatalf("project %q: chat did not reach the data plane: %#v", test.projectID, seen)
		}
		if got := seen.Header.Get("OpenAI-Project"); got != test.expected {
			t.Fatalf("project %q rendered OpenAI-Project=%q on a Chat request", test.projectID, got)
		}
		streamRequest := chatRequest
		streamRequest.Request.Stream = true
		seen = nil
		if _, err := adapter.ChatStream(context.Background(), streamRequest, func(semantic.Event) error { return nil }); err != nil {
			t.Fatalf("project %q: chat stream: %v", test.projectID, err)
		}
		if seen == nil || seen.Header.Get("Accept") != "text/event-stream" {
			t.Fatalf("project %q: the stream did not reach the data plane: %#v", test.projectID, seen)
		}
		if got := seen.Header.Get("OpenAI-Project"); got != test.expected {
			t.Fatalf("project %q rendered OpenAI-Project=%q on a ChatStream request", test.projectID, got)
		}
		adapter.Close()
	}
}

// The Mantle status matrix, one table rather than a test per code. 401 and 403
// are the ones that decide whether an expired key or a project the caller has
// no rights to silently moves traffic to a standby deployment: they must be
// classified as authentication and must not be retryable.
func TestResponsesAdapterClassifiesTheMantleStatusMatrix(t *testing.T) {
	for _, test := range []struct {
		status    int
		class     provider.ErrorClass
		retryable bool
	}{
		{401, provider.ErrorAuthentication, false},
		{403, provider.ErrorAuthentication, false},
		{400, provider.ErrorBadRequest, false},
		{404, provider.ErrorBadRequest, false},
		{408, provider.ErrorTimeout, true},
		{429, provider.ErrorRateLimit, true},
		{500, provider.ErrorProvider5xx, true},
		{502, provider.ErrorProvider5xx, true},
		{503, provider.ErrorProvider5xx, true},
		{504, provider.ErrorTimeout, true},
	} {
		adapter := testAdapter(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: test.status,
				Header:     http.Header{"X-Amzn-Requestid": []string{"aws-request-matrix"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"denied","type":"access_denied"}}`)),
			}, nil
		}))
		_, err := adapter.Chat(context.Background(), mantleChatCall())
		var classified *provider.Error
		if !errors.As(err, &classified) {
			t.Fatalf("status %d was not classified: %v", test.status, err)
		}
		if classified.Class != test.class || classified.Retryable != test.retryable {
			t.Fatalf("status %d classified as %s retryable=%v", test.status, classified.Class, classified.Retryable)
		}
		if classified.ProviderRequestID != "aws-request-matrix" {
			t.Fatalf("status %d lost the AWS request id: %q", test.status, classified.ProviderRequestID)
		}
		if strings.Contains(classified.Message, "access_denied") {
			t.Fatalf("status %d carried the provider error type into the message: %q", test.status, classified.Message)
		}
		// The type is kept, out of the sentence and in the identifier field the
		// attempt log prints. A refusal that reaches the operator as a bare
		// status says a request was refused without saying for what.
		if classified.ProviderCode != "access_denied" {
			t.Fatalf("status %d dropped the refusal identifier: %q", test.status, classified.ProviderCode)
		}
	}
}

// The parameter a refusal names is the part an operator acts on, and Mantle
// answers in the OpenAI error shape, so both halves arrive on the wire. The
// sentence is a provider response body and stays inside the error; the code,
// joined to the parameter, is what leaves it. "unsupported_parameter" without
// the field names a category, not something to change.
func TestResponsesAdapterKeepsTheRefusedParameterInTheIdentifier(t *testing.T) {
	adapter := testAdapter(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 400,
			Header:     http.Header{"X-Amzn-Requestid": []string{"aws-request-param"}},
			Body: io.NopCloser(strings.NewReader(
				`{"error":{"message":"Unsupported parameter: 'max_completion_tokens'.","type":"invalid_request_error","param":"max_completion_tokens","code":"unsupported_parameter"}}`)),
		}, nil
	}))
	_, err := adapter.Chat(context.Background(), mantleChatCall())
	var classified *provider.Error
	if !errors.As(err, &classified) {
		t.Fatalf("refusal was not classified: %v", err)
	}
	if classified.Class != provider.ErrorBadRequest || classified.ProviderRequestID != "aws-request-param" {
		t.Fatalf("unexpected classification: class=%s request_id=%q", classified.Class, classified.ProviderRequestID)
	}
	if classified.ProviderCode != "unsupported_parameter:max_completion_tokens" {
		t.Fatalf("refusal identifier lost the parameter: %q", classified.ProviderCode)
	}
	if strings.Contains(classified.ProviderCode, "Unsupported parameter") {
		t.Fatalf("provider sentence reached the identifier: %q", classified.ProviderCode)
	}
}

// A project the key has no rights to, or one that has been archived, answers
// 403 with a normal error envelope. It has to land in the same non-retryable
// authentication class as a bad key, because the operator response — fix the
// provider record — is the same and falling back would hide it.
func TestResponsesAdapterTreatsAnUnusableProjectAsAuthenticationFailure(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"The project proj_archived is archived.","type":"invalid_request_error"}}`,
		`{"error":{"message":"not authorized to access project","type":"access_denied"}}`,
	} {
		adapter := testAdapter(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.Header.Get("OpenAI-Project") != "" {
				t.Fatalf("the default-project adapter sent a project header: %v", request.Header)
			}
			return &http.Response{StatusCode: 403, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}))
		_, err := adapter.Chat(context.Background(), mantleChatCall())
		var classified *provider.Error
		if !errors.As(err, &classified) {
			t.Fatalf("unclassified project failure: %v", err)
		}
		if classified.Class != provider.ErrorAuthentication || classified.Retryable {
			t.Fatalf("project failure classified as %s retryable=%v", classified.Class, classified.Retryable)
		}
	}
}

// An authentication failure mid-stream must not be retryable either, and the
// stream must not be reported as ambiguous when nothing was emitted.
func TestResponsesAdapterStreamAuthenticationFailureIsTerminal(t *testing.T) {
	for _, status := range []int{401, 403} {
		adapter := testAdapter(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"denied"}}`))}, nil
		}))
		emitted := 0
		_, err := adapter.ChatStream(context.Background(), mantleChatCall(), func(semantic.Event) error {
			emitted++
			return nil
		})
		var classified *provider.Error
		if !errors.As(err, &classified) {
			t.Fatalf("status %d was not classified: %v", status, err)
		}
		if classified.Class != provider.ErrorAuthentication || classified.Retryable || classified.Ambiguous {
			t.Fatalf("status %d stream error: %#v", status, classified)
		}
		if emitted != 0 {
			t.Fatalf("status %d emitted %d events before failing", status, emitted)
		}
	}
}

// A body that is not a well-formed Responses document is a malformed provider
// answer, not a successful one with missing fields.
func TestResponsesAdapterRefusesAMalformedBody(t *testing.T) {
	adapter := testAdapter(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"id":"resp_1","output":[` + strings.Repeat(`{"type":"message","content":[]},`, 1) + `]}`)),
		}, nil
	}))
	if _, err := adapter.Chat(context.Background(), mantleChatCall()); err == nil {
		t.Fatal("a malformed Responses body was accepted")
	}
}

// The oversize rule is a byte ceiling, tested at its own boundary rather than
// by allocating a 16 MiB fixture: readLimited must refuse limit+1 and accept
// exactly limit, or a large provider answer would be silently truncated into a
// plausible-looking short one.
func TestReadLimitedRefusesRatherThanTruncates(t *testing.T) {
	payload, err := readLimited(strings.NewReader(strings.Repeat("a", 64)), 64)
	if err != nil || len(payload) != 64 {
		t.Fatalf("a body exactly at the limit was rejected: %d %v", len(payload), err)
	}
	if _, err := readLimited(strings.NewReader(strings.Repeat("a", 65)), 64); err == nil {
		t.Fatal("a body past the limit was truncated instead of refused")
	}
}

func mantleChatCall() provider.ChatCall {
	return provider.ChatCall{
		RequestID: "request_1", ProviderModel: "model",
		Request: openaiapi.ChatCompletionRequest{
			Model:    "public",
			Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}},
		},
	}
}

// The code reaches a log attribute, a durable probe result and a console cell,
// and each of those takes whatever the adapter hands it. An upstream is free to
// answer with a wall of text, or with the credential it has just rejected —
// which is exactly what the gateway's own logging comment says it will not rely
// on a pattern denylist to catch. So it is bounded where it is born.
func TestAnUpstreamRefusalCodeIsBoundedBeforeItLeavesTheAdapter(t *testing.T) {
	for name, test := range map[string]struct {
		code, param, want string
	}{
		"an ordinary refusal":  {"unsupported_parameter", "image_url", "unsupported_parameter:image_url"},
		"an indexed JSON path": {"invalid_image_url", "messages[0].content[1].image_url", "invalid_image_url:messages[0].content[1].image_url"},
		// The half that decides the verdict survives the half that only annotates it.
		"a sentence in param":  {"unsupported_parameter", "the messages you sent", "unsupported_parameter"},
		"an echoed credential": {"invalid_api_key", "sk-" + strings.Repeat("a", 200), "invalid_api_key"},
		"a wall of text":       {strings.Repeat("x", 4096), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			envelope := openaiapi.ErrorEnvelope{}
			envelope.Error.Code = test.code
			if test.param != "" {
				param := test.param
				envelope.Error.Param = &param
			}
			if got := refusalCode(envelope); got != test.want {
				t.Fatalf("refusalCode = %q, want %q", got, test.want)
			}
		})
	}
}

// Mantle answers in the OpenAI error shape, which is the one shape that can name
// the refused field as unsupported. That distinction is what a capability probe
// spends: an unattributed refusal only becomes a verdict when a baseline probe
// already proved the rest of the request good, and a named one stands alone.
func TestResponsesAdapterMapsTheRefusalKindFromTheCode(t *testing.T) {
	for _, test := range []struct {
		status int
		body   string
		want   provider.RefusalKind
	}{
		{400, `{"error":{"message":"no","code":"unsupported_parameter","param":"reasoning"}}`, provider.RefusalUnsupported},
		{400, `{"error":{"message":"no","code":"unsupported_value","param":"reasoning.effort"}}`, provider.RefusalUnsupported},
		{400, `{"error":{"message":"no","type":"invalid_request_error"}}`, provider.RefusalInvalid},
		// Not a refusal of the request body. ErrorBadRequest is the
		// fall-through of the status switch, so this arrives looking exactly
		// like a 400 and must not be read as one.
		{404, `{"error":{"message":"no","code":"model_not_found"}}`, provider.RefusalNone},
		// Neither an unreadable body nor an envelope with no identifier says
		// anything about the request.
		{400, `<html>bad gateway</html>`, provider.RefusalNone},
		{400, `{"error":{"message":"no"}}`, provider.RefusalNone},
		// Not a refusal of the request body at all.
		{429, `{"error":{"message":"slow down","type":"rate_limit_error"}}`, provider.RefusalNone},
		{500, `{"error":{"message":"boom"}}`, provider.RefusalNone},
	} {
		adapter := testAdapter(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: test.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(test.body))}, nil
		}))
		_, err := adapter.Chat(context.Background(), mantleChatCall())
		var classified *provider.Error
		if !errors.As(err, &classified) {
			t.Fatalf("status %d was not classified: %v", test.status, err)
		}
		if classified.Refusal != test.want {
			t.Fatalf("status %d body %s mapped to %q, want %q", test.status, test.body, classified.Refusal, test.want)
		}
	}
}

// Mantle reads the hint through the shared parser: an HTTP date is a hint, and
// a number past a day saturates rather than overflowing.
func TestMantleRetryAfterUsesTheSharedParser(t *testing.T) {
	for value, check := range map[string]func(time.Duration) bool{
		time.Now().Add(time.Minute).UTC().Format(http.TimeFormat): func(d time.Duration) bool { return d > 50*time.Second && d <= time.Minute },
		"9223372036854775807": func(d time.Duration) bool { return d == provider.MaxRetryAfter },
	} {
		response := &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{value}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"slow down"}}`))}
		var classified *provider.Error
		if !errors.As(decodeHTTPError(response, false), &classified) || !check(classified.RetryAfter) {
			t.Errorf("Retry-After %q = %#v", value, classified)
		}
	}
}

func TestMantleStatelessStreamRejectsInconsistentOutput(t *testing.T) {
	for _, tc := range []struct{ name, delta, terminal string }{
		{"text mismatch", `{"type":"response.output_text.delta","delta":"wrong"}`, mantleReasoningBody},
		{"summary mismatch", `{"type":"response.reasoning_summary_text.delta","delta":"wrong"}`, mantleReasoningBody},
		{"mixed refusal", `{"type":"response.refusal.delta","delta":"no"}`, mantleReasoningBody},
		{"changed status", "", strings.Replace(mantleReasoningBody, "completed", "incomplete", 1)},
		{"empty completion", "", `{"id":"resp_1","model":"openai.gpt-5.6-sol","status":"completed","output":[]}`},
		{"replay only", "", `{"id":"resp_1","model":"openai.gpt-5.6-sol","status":"completed","output":[{"id":"rs_1","type":"reasoning","summary":[]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := responseStreamState{started: true, id: "resp_1", model: "openai.gpt-5.6-sol", openAI: &statelessStream{}, emit: func(e semantic.Event) error { return e.Validate() }}
			if tc.delta != "" {
				var delta openaiapi.ResponseStreamEvent
				if err := json.Unmarshal([]byte(tc.delta), &delta); err != nil {
					t.Fatal(err)
				}
				if err := state.accept(delta); err != nil {
					t.Fatal(err)
				}
			}
			var response openaiapi.Response
			if err := json.Unmarshal([]byte(tc.terminal), &response); err != nil {
				t.Fatal(err)
			}
			err := state.accept(openaiapi.ResponseStreamEvent{Type: "response.completed", Response: &response})
			var failure *provider.Error
			if !errors.As(err, &failure) || failure.Class != provider.ErrorMalformed || !failure.Ambiguous || state.terminal {
				t.Fatalf("unexpected terminal result: %v", err)
			}
			if response.Usage != nil && (state.usage == nil || state.usage.TotalTokens != 6) {
				t.Fatal("terminal validation lost reported usage")
			}
		})
	}
}

func TestMantleStatelessStreamPreservesUTF8(t *testing.T) {
	var text strings.Builder
	state := responseStreamState{started: true, id: "resp_1", model: "m", openAI: &statelessStream{}, emit: func(e semantic.Event) error {
		if err := e.Validate(); err != nil {
			return err
		}
		for _, out := range e.Outputs {
			for _, part := range out.Content {
				if !utf8.ValidString(part.Text) {
					t.Fatal("split codepoint")
				}
				text.WriteString(part.Text)
			}
		}
		return nil
	}}
	want := strings.Repeat("你好", 12000)
	if err := state.accept(openaiapi.ResponseStreamEvent{Type: "response.output_text.delta", Delta: want}); err != nil {
		t.Fatal(err)
	}
	if err := state.accept(openaiapi.ResponseStreamEvent{Type: "response.completed", Response: &openaiapi.Response{ID: "resp_1", Model: "m"}}); err != nil {
		t.Fatal(err)
	}
	if text.String() != want {
		t.Fatal("lost or duplicated text")
	}
}

func TestResponsesStreamRejectsInvalidFirstFrameWithoutLosingTerminalUsage(t *testing.T) {
	const (
		created  = `data: {"type":"response.created","response":{"id":"resp_1","model":"m"}}` + "\n\n"
		snapshot = `"response":{"id":"resp_1","model":"m","usage":{"input_tokens":12,"output_tokens":8,"total_tokens":20}}`
		terminal = `data: {"type":"response.completed",` + snapshot + "}\n\n"
	)
	for _, tt := range []struct {
		name, body string
		wantUsage  bool
	}{
		{"EOF", "", false},
		{"done only", "data: [DONE]\n\n", false},
		{"invalid JSON", "data: {\n\n", false},
		{"mismatched event", "event: response.created\n" + terminal, false},
		{"missing identity", "data: {\"type\":\"response.created\"}\n\n", false},
		{"early delta", `data: {"type":"response.output_text.delta","delta":"hi"}` + "\n\n", false},
		{"early lifecycle", `data: {"type":"response.in_progress"}` + "\n\n", false},
		{"unknown event", `data: {"type":"unsupported"}` + "\n\n", false},
		{"error", `data: {"type":"error","code":"server_error"}` + "\n\n", false},
		{"missing created", terminal, true},
		{"incomplete", strings.Replace(terminal, "completed", "incomplete", 1), true},
		{"failed", strings.Replace(terminal, "completed", "failed", 1), true},
		{"changed response", created + strings.Replace(terminal, "resp_1", "resp_2", 1), false},
		{"changed model", created + strings.Replace(terminal, `"model":"m"`, `"model":"other"`, 1), false},
		{"negative input", strings.Replace(terminal, "12", "-1", 1), false},
		{"negative output", strings.Replace(terminal, "8", "-1", 1), false},
		{"negative total", strings.Replace(terminal, "20", "-1", 1), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			adapter := testAdapter(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
			}))
			usage, err := adapter.ChatStream(t.Context(), mantleChatCall(), func(semantic.Event) error {
				t.Fatal("invalid stream reached the caller")
				return nil
			})
			var failure *provider.Error
			if !errors.As(err, &failure) || !failure.Ambiguous || failure.Retryable {
				t.Fatalf("want ambiguous stream failure, got %+v", failure)
			}
			if (usage != nil) != tt.wantUsage || usage != nil && (usage.PromptTokens != 12 || usage.CompletionTokens != 8) {
				t.Fatalf("usage=%+v", usage)
			}
		})
	}
}
