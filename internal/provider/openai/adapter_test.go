package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/semantic"
)

func TestKimiCodePaymentRequiredUsesSubscriptionSemantics(t *testing.T) {
	classified := (&Adapter{kimiCode: true}).classifyHTTPError(http.StatusPaymentRequired, upstreamRefusal{})
	if classified.Class != provider.ErrorUnknown || classified.FailureReason != provider.FailureReasonEntitlementVerificationUnavailable ||
		!classified.Retryable || classified.Ambiguous {
		t.Fatalf("Kimi Code 402 classification = %#v", classified)
	}
}

func TestBedrockMantleChatUsesBearerAPIKeyAndOpenAIPath(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://bedrock-mantle.us-east-1.api.aws/v1/chat/completions" || request.Header.Get("Authorization") != "Bearer bedrock-key" || request.Header.Get("x-api-key") != "" {
			t.Fatalf("unexpected Mantle request: %s %#v", request.URL, request.Header)
		}
		// Halro addresses the account's default Bedrock project, so OpenAI-Project
		// is never sent, nor is the Anthropic protocol's spelling of the same
		// resource on an OpenAI-shaped request.
		assertNoBedrockResourceHeaders(t, request.Header)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"chatcmpl_1","object":"chat.completion","created":1,"model":"amazon.nova-pro","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)), Request: request}, nil
	})}
	endpoint, _ := url.Parse("https://bedrock-mantle.us-east-1.api.aws")
	authorizer, err := provider.NewStaticHeaderAuthorizer(domain.CredentialBedrockAPIKey, "Authorization", "Bearer ", []byte("bedrock-key"), "api-key", "x-api-key")
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := NewWithOptions(Options{Endpoint: endpoint, Authorizer: authorizer, Client: client, ProviderType: string(domain.ProviderBedrock), CredentialScheme: domain.CredentialBedrockAPIKey, Capabilities: provider.Capabilities{Chat: true}})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	if adapter.Type() != string(domain.ProviderBedrock) {
		t.Fatalf("adapter type=%q", adapter.Type())
	}
	_, err = adapter.Chat(context.Background(), provider.ChatCall{RequestID: "req", ProviderModel: "amazon.nova-pro", Request: openaiapi.ChatCompletionRequest{Model: "public", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}}})
	if err != nil {
		t.Fatal(err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type failingResponseReader struct{}

func (failingResponseReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestAcceptedUnaryResponseFailuresAreAmbiguous(t *testing.T) {
	chatRequest := provider.ChatCall{
		RequestID: "req_accepted", ProviderModel: "provider-model",
		Request: openaiapi.ChatCompletionRequest{
			Model:    "public-model",
			Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}},
		},
	}
	tests := []struct {
		name      string
		body      func() io.Reader
		responses bool
		embed     bool
	}{
		{name: "chat malformed JSON", body: func() io.Reader { return strings.NewReader(`{"id":"accepted"`) }},
		{name: "chat missing envelope", body: func() io.Reader { return strings.NewReader(`{}`) }},
		{name: "chat body read failure", body: func() io.Reader { return failingResponseReader{} }},
		{name: "chat oversized body", body: func() io.Reader { return strings.NewReader(strings.Repeat(" ", maxResponseBytes+1)) }},
		{name: "responses malformed JSON", responses: true, body: func() io.Reader { return strings.NewReader(`{"id":"accepted"`) }},
		{name: "embeddings missing envelope", embed: true, body: func() io.Reader { return strings.NewReader(`{}`) }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(test.body()), Request: request,
				}, nil
			})}
			endpoint, _ := url.Parse("https://provider.example")
			adapter, err := NewWithOptions(Options{
				Endpoint: endpoint, APIKey: []byte("provider-key"), Client: client,
				ProviderType: "openai", Responses: test.responses,
				Capabilities: provider.Capabilities{Chat: true, Embeddings: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer adapter.Close()
			if test.embed {
				_, err = adapter.Embed(context.Background(), provider.EmbeddingCall{
					RequestID: "req_accepted", ProviderModel: "provider-model",
					Request: openaiapi.EmbeddingRequest{Model: "public-model", Input: json.RawMessage(`["hello"]`)},
				})
			} else {
				_, err = adapter.Chat(context.Background(), chatRequest)
			}
			var classified *provider.Error
			if !errors.As(err, &classified) || classified.Class != provider.ErrorMalformed || !classified.Ambiguous {
				t.Fatalf("accepted response error = %#v, want ambiguous malformed", err)
			}
		})
	}
}

func TestRejectedUnaryResponseIsDefinitive(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{"error":{"message":"rejected"}}`)), Request: request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://provider.example")
	adapter, err := New(endpoint, []byte("provider-key"), client)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	_, err = adapter.Chat(context.Background(), provider.ChatCall{
		RequestID: "req_rejected", ProviderModel: "provider-model",
		Request: openaiapi.ChatCompletionRequest{Model: "public-model", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}}},
	})
	var classified *provider.Error
	if !errors.As(err, &classified) || classified.Ambiguous {
		t.Fatalf("rejected response error = %#v, want definitive refusal", err)
	}
}

func TestChatTransformsPublicModelAndAuthorization(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://provider.example/v1/chat/completions" {
			t.Fatalf("unexpected URL: %s", request.URL)
		}
		if request.Header.Get("Authorization") != "Bearer provider-key" {
			t.Fatal("provider authorization was not set")
		}
		if request.Header.Get("X-Request-ID") != "req_1" {
			t.Fatal("request ID was not propagated")
		}
		var got openaiapi.ChatCompletionRequest
		if err := json.NewDecoder(request.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Model != "gpt-test" || got.Stream {
			t.Fatalf("unexpected provider request: %#v", got)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{
				"id":"chatcmpl_1","object":"chat.completion","created":1,"model":"gpt-test",
				"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}
			}`)),
			Request: request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://provider.example")
	adapter, err := New(endpoint, []byte("provider-key"), client)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()

	response, err := adapter.Chat(context.Background(), provider.ChatCall{
		RequestID:     "req_1",
		ProviderModel: "gpt-test",
		Request: openaiapi.ChatCompletionRequest{
			Model:    "chat",
			Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.ID != "chatcmpl_1" || response.Usage == nil || response.Usage.TotalTokens != 3 {
		t.Fatalf("unexpected response: %#v", response)
	}
}

func TestAzureChatUsesDeploymentPathAPIKeyAndOmitsModel(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		want := "https://resource.openai.azure.com/openai/deployments/chat-prod/chat/completions?api-version=2025-01-01"
		if request.URL.String() != want {
			t.Fatalf("unexpected URL: %s", request.URL)
		}
		if request.Header.Get("api-key") != "azure-key" || request.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected auth headers: %#v", request.Header)
		}
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(request.Body).Decode(&raw); err != nil {
			t.Fatal(err)
		}
		if _, exists := raw["model"]; exists {
			t.Fatal("azure deployment request must omit model")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{
				"id":"chatcmpl_azure","object":"chat.completion","created":1,"model":"deployment",
				"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]
			}`)),
			Request: request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://resource.openai.azure.com")
	adapter, err := NewWithOptions(Options{
		Endpoint: endpoint, APIKey: []byte("azure-key"), Client: client,
		ProviderType: "azure_openai", APIVersion: "2025-01-01", Azure: true,
		Capabilities: provider.Capabilities{Chat: true, Streaming: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	if adapter.Type() != "azure_openai" {
		t.Fatalf("type=%q", adapter.Type())
	}
	_, err = adapter.Chat(context.Background(), provider.ChatCall{
		RequestID: "req_azure", ProviderModel: "chat-prod",
		Request: openaiapi.ChatCompletionRequest{
			Model: "public-chat",
			Messages: []openaiapi.Message{{
				Role: "user", Content: openaiapi.TextContent("hello"),
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCompatibleBaseV1IsNotDuplicatedAndOptionalStreamUsageIsOmitted(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://compatible.example/v1/chat/completions" {
			t.Fatalf("unexpected URL: %s", request.URL)
		}
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(request.Body).Decode(&raw); err != nil {
			t.Fatal(err)
		}
		if _, exists := raw["stream_options"]; exists {
			t.Fatal("generic compatible profile must not force stream_options")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
			Request:    request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://compatible.example/v1")
	adapter, err := NewWithOptions(Options{
		Endpoint: endpoint, APIKey: []byte("compatible-key"), Client: client,
		ProviderType: "openai_compatible",
		Capabilities: provider.Capabilities{Chat: true, Streaming: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	_, err = adapter.ChatStream(context.Background(), provider.ChatCall{
		RequestID: "req_compatible", ProviderModel: "local-model",
		Request: openaiapi.ChatCompletionRequest{
			Model: "chat", Stream: true,
			Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}},
		},
	}, func(semantic.Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
}

func TestProfileOperationURLs(t *testing.T) {
	tests := []struct {
		name       string
		base       string
		model      string
		operation  string
		azure      bool
		apiVersion string
		prefix     string
		want       string
	}{
		{
			name: "deepseek base", base: "https://api.deepseek.com",
			model: "deepseek-v4-flash", operation: "chat/completions",
			want: "https://api.deepseek.com/v1/chat/completions",
		},
		{
			name: "compatible v1 base", base: "https://llm.internal/v1",
			model: "model", operation: "embeddings",
			want: "https://llm.internal/v1/embeddings",
		},
		{
			// A path-bearing base is literal: no /v1 is inserted, so endpoints
			// versioned as /v4 (Z.AI) or anything else are configurable.
			name: "compatible non-v1 versioned base", base: "https://api.z.ai/api/paas/v4",
			model: "glm-4-flash", operation: "chat/completions",
			want: "https://api.z.ai/api/paas/v4/chat/completions",
		},
		{
			name: "compatible path base wanting v1 spells it out", base: "https://llm.internal/openai/v1",
			model: "model", operation: "chat/completions",
			want: "https://llm.internal/openai/v1/chat/completions",
		},
		{
			// Bedrock Mantle serves each model from exactly one of two routes on
			// one host, so the route is fixed by the profile rather than joined
			// from the base. The base stays the bare origin because that is what
			// the credential is bound to.
			name: "bedrock mantle openai route", base: "https://bedrock-mantle.us-east-2.api.aws",
			model: "openai.gpt-5.6-sol", operation: "chat/completions", prefix: "openai/v1",
			want: "https://bedrock-mantle.us-east-2.api.aws/openai/v1/chat/completions",
		},
		{
			name: "bedrock mantle default route", base: "https://bedrock-mantle.us-east-2.api.aws",
			model: "qwen.qwen3-32b", operation: "chat/completions", prefix: "v1",
			want: "https://bedrock-mantle.us-east-2.api.aws/v1/chat/completions",
		},
		{
			name: "azure deployment", base: "https://resource.openai.azure.com",
			model: "embedding/prod", operation: "embeddings", azure: true,
			apiVersion: "2025-01-01",
			want:       "https://resource.openai.azure.com/openai/deployments/embedding%2Fprod/embeddings?api-version=2025-01-01",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			endpoint, _ := url.Parse(test.base)
			adapter := &Adapter{
				endpoint: endpoint, azure: test.azure, apiVersion: test.apiVersion,
				operationPathPrefix: test.prefix,
			}
			operationURL := adapter.operationURL(test.model, test.operation)
			got := operationURL.String()
			if got != test.want {
				t.Fatalf("URL=%q want=%q", got, test.want)
			}
		})
	}
}

// Discovery does not address the route the operations do, because on the only
// upstream that pins one the catalogue is not route-scoped. Measured on a real
// Bedrock Mantle account, 2026-08-25 (us-east-2): GET /v1/models is 200 and GET
// /openai/v1/models is 404, and the same split holds for /models/{id}. The
// earlier reading — discovery follows the operation prefix — 404'd every model
// list and every connection test on the two /openai/v1 profiles.
func TestModelCatalogIsNotScopedToTheOperationRoute(t *testing.T) {
	for _, test := range []struct {
		name, base, prefix, want string
	}{
		{"default route", "https://api.openai.com", "", "https://api.openai.com/v1/models"},
		{"literal base path", "https://llm.internal/api/paas/v4", "", "https://llm.internal/api/paas/v4/models"},
		{"bedrock mantle openai route", "https://bedrock-mantle.us-east-2.api.aws", "openai/v1", "https://bedrock-mantle.us-east-2.api.aws/v1/models"},
		{"bedrock mantle default route", "https://bedrock-mantle.us-east-2.api.aws", "v1", "https://bedrock-mantle.us-east-2.api.aws/v1/models"},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoint, _ := url.Parse(test.base)
			adapter := &Adapter{endpoint: endpoint, operationPathPrefix: test.prefix}
			catalog, err := adapter.modelCatalogURL()
			if err != nil {
				t.Fatal(err)
			}
			if got := catalog.String(); got != test.want {
				t.Fatalf("catalog URL=%q want=%q", got, test.want)
			}
		})
	}
}

// The divergence is deliberate and has to stay visible: the pinned route still
// carries every operation, and only the catalogue falls back to /v1. A change
// that quietly unifies them breaks one side or the other.
func TestPinnedRouteCarriesOperationsWhileCatalogStaysOnV1(t *testing.T) {
	endpoint, _ := url.Parse("https://bedrock-mantle.us-east-2.api.aws")
	adapter := &Adapter{endpoint: endpoint, operationPathPrefix: "openai/v1"}
	catalog, err := adapter.modelCatalogURL()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := catalog.Path, "/v1/models"; got != want {
		t.Fatalf("catalog path=%q want=%q", got, want)
	}
	if got, want := adapter.operationURL("openai.gpt-5.5", "chat/completions").Path, "/openai/v1/chat/completions"; got != want {
		t.Fatalf("operation path=%q want=%q", got, want)
	}
}

func TestExplicitEmptyCatalogPrefixDoesNotInsertOpenAIVersion(t *testing.T) {
	endpoint, _ := url.Parse("https://provider.example/root")
	empty := ""
	adapter := &Adapter{endpoint: endpoint, catalogPathExplicit: true, catalogPathPrefix: empty}
	catalog, err := adapter.modelCatalogURL()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := catalog.Path, "/root/models"; got != want {
		t.Fatalf("catalog path=%q want=%q", got, want)
	}
}

func TestListInvocationTargetsUsesBoundCatalogEndpointAndParsesIDs(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet || request.URL.String() != "https://provider.example/v1/models" {
			t.Fatalf("unexpected catalog request: %s %s", request.Method, request.URL)
		}
		if request.Header.Get("Authorization") != "Bearer provider-key" {
			t.Fatal("catalog authorization was not set")
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header),
			Body:    io.NopCloser(strings.NewReader(`{"object":"list","data":[{"id":"gpt-b","owned_by":"openai"},{"id":" gpt-a ","owned_by":" owner "},{"id":""}]}`)),
			Request: request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://provider.example")
	adapter, err := New(endpoint, []byte("provider-key"), client)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	models, err := adapter.ListInvocationTargets(context.Background(), domain.TargetQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0].TargetID != "gpt-b" || models[1].TargetID != "gpt-a" || models[1].OwnedBy != "owner" {
		t.Fatalf("models=%#v", models)
	}
}

func TestCompatibleInvocationTargetDoesNotInferCanonicalModelFromSameName(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{
				"data":[{"id":"gpt-5","owned_by":"system","capabilities":{"vision":true}}]
			}`)), Request: request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://compatible.example")
	adapter, err := NewWithOptions(Options{
		Endpoint: endpoint, APIKey: []byte("provider-key"), Client: client,
		ProviderType: string(domain.ProviderOpenAICompatible),
		Capabilities: provider.Capabilities{Chat: true, Streaming: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()

	targets, err := adapter.ListInvocationTargets(context.Background(), domain.TargetQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].TargetKind != domain.TargetCustomEndpointModel {
		t.Fatalf("targets=%#v", targets)
	}
	if targets[0].CanonicalModelRef != "" || targets[0].MetadataSource != domain.MetadataSourceNone || len(targets[0].Metadata.SupportedOperations) != 0 {
		t.Fatalf("compatible identity inferred canonical capabilities: %#v", targets[0])
	}
}

func TestHTTPErrorClassification(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"busy"}}`)),
			Header:     make(http.Header),
			Request:    request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://provider.example")
	adapter, err := New(endpoint, []byte("provider-key"), client)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	_, err = adapter.Chat(context.Background(), provider.ChatCall{
		RequestID:     "req_1",
		ProviderModel: "gpt-test",
		Request: openaiapi.ChatCompletionRequest{
			Model:    "chat",
			Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}},
		},
	})
	var providerError *provider.Error
	if !errors.As(err, &providerError) || providerError.Class != provider.ErrorRateLimit || !providerError.Retryable {
		t.Fatalf("unexpected error: %#v", err)
	}
}

func TestProviderAuthorizationCannotBeOverriddenByExistingHeaders(t *testing.T) {
	endpoint, _ := url.Parse("https://provider.example")
	openAI, err := New(endpoint, []byte("provider-key"), http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	defer openAI.Close()
	request, _ := http.NewRequest(http.MethodPost, endpoint.String(), nil)
	request.Header.Set("Authorization", "Bearer client-controlled")
	request.Header.Set("api-key", "client-controlled")
	openAI.prepareRequest(request)
	if request.Header.Get("Authorization") != "Bearer provider-key" || request.Header.Get("api-key") != "" {
		t.Fatalf("OpenAI provider credentials were not authoritative: %#v", request.Header)
	}

	azure, err := NewWithOptions(Options{
		Endpoint: endpoint, APIKey: []byte("azure-key"), Client: http.DefaultClient,
		ProviderType: "azure_openai", APIVersion: "2025-01-01", Azure: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer azure.Close()
	request.Header.Set("Authorization", "Bearer client-controlled")
	request.Header.Set("api-key", "client-controlled")
	azure.prepareRequest(request)
	if request.Header.Get("api-key") != "azure-key" || request.Header.Get("Authorization") != "" {
		t.Fatalf("Azure provider credentials were not authoritative: %#v", request.Header)
	}
}

func TestFakeProviderHTTPErrorMatrix(t *testing.T) {
	tests := []struct {
		status    int
		class     provider.ErrorClass
		retryable bool
		ambiguous bool
	}{
		{http.StatusBadRequest, provider.ErrorBadRequest, false, false},
		{http.StatusUnauthorized, provider.ErrorAuthentication, false, false},
		{http.StatusForbidden, provider.ErrorAuthentication, false, false},
		{http.StatusRequestTimeout, provider.ErrorTimeout, true, false},
		{http.StatusTooManyRequests, provider.ErrorRateLimit, true, false},
		// A stated refusal to serve retries; anything else past dispatch may
		// have run upstream, so it neither retries nor settles as free.
		{http.StatusServiceUnavailable, provider.ErrorProvider5xx, true, false},
		{http.StatusInternalServerError, provider.ErrorProvider5xx, false, true},
		{http.StatusBadGateway, provider.ErrorProvider5xx, false, true},
		{http.StatusGatewayTimeout, provider.ErrorProvider5xx, false, true},
	}
	for _, test := range tests {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			got := classifyHTTPError(test.status, upstreamRefusal{Message: "synthetic provider failure"})
			if got.Class != test.class || got.Retryable != test.retryable ||
				got.Ambiguous != test.ambiguous || got.StatusCode != test.status {
				t.Fatalf("status=%d error=%#v", test.status, got)
			}
		})
	}
}

// TestUpstreamRefusalMessageMatchesStatus covers the sentence half of a
// classified refusal: whatever fills it, it must be either something the
// upstream actually wrote or a stand-in that agrees with the status beside it.
// The regression this pins down shipped a stand-in reading "Bad Gateway" onto
// every unparseable body, so a probe against a path the upstream does not have
// logged "provider error (404): Bad Gateway" — two different failures in one
// line, sending the operator to look for a gateway that was never involved.
func TestUpstreamRefusalMessageMatchesStatus(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			name:   "upstream sentence is quoted verbatim",
			status: http.StatusNotFound,
			body:   `{"error":{"message":"The model does not exist","code":"model_not_found"}}`,
			want:   "provider error (404): The model does not exist",
		},
		{
			// What a proxy, a CDN, or a route the upstream does not serve
			// returns: a body that never parses as an OpenAI envelope.
			name:   "html body names no status but its own",
			status: http.StatusNotFound,
			body:   "<html><head><title>404 Not Found</title></head></html>",
			want:   "provider error (404): upstream sent no OpenAI-shaped error body",
		},
		{
			name:   "empty body names no status but its own",
			status: http.StatusNotFound,
			body:   "",
			want:   "provider error (404): upstream sent no OpenAI-shaped error body",
		},
		{
			// Shaped correctly, but the provider declined to say why. That is a
			// different fact from the body being unreadable, and an operator
			// chasing the two looks in different places.
			name:   "well-formed envelope with no sentence",
			status: http.StatusNotFound,
			body:   `{"error":{"code":"model_not_found"}}`,
			want:   "provider error (404): upstream sent no error message",
		},
		{
			name:   "a real 502 still reads as one",
			status: http.StatusBadGateway,
			body:   "<html>502</html>",
			want:   "provider error (502): upstream sent no OpenAI-shaped error body",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := classifyHTTPError(test.status, limitedErrorMessage(strings.NewReader(test.body)))
			if got.Message != test.want {
				t.Fatalf("message = %q, want %q", got.Message, test.want)
			}
			// The stand-in is Halro's own prose, so nothing stops a later edit
			// from reaching for another status name again. Reject any that is
			// not this response's own.
			for status := 400; status < 600; status++ {
				name := http.StatusText(status)
				if name == "" || status == test.status {
					continue
				}
				if strings.Contains(got.Message, name) {
					t.Fatalf("message %q borrows the name of status %d (%q)", got.Message, status, name)
				}
			}
		})
	}
}

func TestChatPropagatesCancellation(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		<-request.Context().Done()
		return nil, request.Context().Err()
	})}
	endpoint, _ := url.Parse("https://provider.example")
	adapter, err := New(endpoint, []byte("provider-key"), client)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = adapter.Chat(ctx, provider.ChatCall{
		RequestID:     "req_1",
		ProviderModel: "gpt-test",
		Request: openaiapi.ChatCompletionRequest{
			Model:    "chat",
			Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}},
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v", err)
	}
	// A cancel is the caller abandoning the request, not a connection failure.
	// Classified as "connect" it read as an upstream network problem and
	// counted against the deployment's availability breaker; it stays
	// ambiguous because the upstream may have served the request anyway.
	var classified *provider.Error
	if !errors.As(err, &classified) {
		t.Fatalf("expected *provider.Error, got %T", err)
	}
	if classified.Class != provider.ErrorCanceled {
		t.Fatalf("class=%q, want %q", classified.Class, provider.ErrorCanceled)
	}
	if classified.Retryable {
		t.Fatal("a canceled request must not be marked retryable")
	}
	if !classified.Ambiguous {
		t.Fatal("a cancel after the request was sent must stay ambiguous")
	}
}

func TestEmbeddingsMapsModelAndDecodesUsage(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://provider.example/v1/embeddings" {
			t.Fatalf("unexpected URL: %s", request.URL)
		}
		var got openaiapi.EmbeddingRequest
		if err := json.NewDecoder(request.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Model != "text-embedding-provider" {
			t.Fatalf("model=%q", got.Model)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{
				"object":"list","model":"text-embedding-provider",
				"data":[{"object":"embedding","embedding":[0.1,0.2],"index":0}],
				"usage":{"prompt_tokens":3,"completion_tokens":0,"total_tokens":3}
			}`)),
			Request: request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://provider.example")
	adapter, err := New(endpoint, []byte("provider-key"), client)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	response, err := adapter.Embed(context.Background(), provider.EmbeddingCall{
		RequestID:     "req_1",
		ProviderModel: "text-embedding-provider",
		Request: openaiapi.EmbeddingRequest{
			Model: "embedding",
			Input: json.RawMessage(`["hello"]`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.Usage == nil || response.Usage.PromptTokens != 3 || len(response.Data) != 1 {
		t.Fatalf("unexpected response: %#v", response)
	}
}

func TestChatStreamParsesSemanticChunksAndUsage(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Accept") != "text/event-stream" {
			t.Fatal("stream accept header was not set")
		}
		var got openaiapi.ChatCompletionRequest
		if err := json.NewDecoder(request.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		if !got.Stream || got.StreamOptions == nil || !got.StreamOptions.IncludeUsage {
			t.Fatalf("usage stream options were not forced: %#v", got)
		}
		body := strings.Join([]string{
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"hel"},"finish_reason":null}]}`,
			"",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":"stop"}]}`,
			"",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[],"usage":{"prompt_tokens":2,"prompt_tokens_details":{"cached_tokens":1}}}`,
			"",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[],"usage":{"completion_tokens":1}}`,
			"",
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[],"usage":{}}`,
			"",
			"data: [DONE]",
			"",
		}, "\n")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://provider.example")
	adapter, err := New(endpoint, []byte("provider-key"), client)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	var chunks []semantic.Event
	usage, err := adapter.ChatStream(context.Background(), provider.ChatCall{
		RequestID:     "req_1",
		ProviderModel: "gpt-test",
		Request: openaiapi.ChatCompletionRequest{
			Model:    "chat",
			Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}},
			Stream:   true,
		},
	}, func(chunk semantic.Event) error {
		chunks = append(chunks, chunk)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 5 || usage == nil || usage.TotalTokens != 3 || usage.PromptTokens != 2 || usage.CachedPromptTokens() != 1 || usage.CompletionTokens != 1 || usage.InputIncomplete || usage.OutputIncomplete {
		t.Fatalf("chunks=%d usage=%#v", len(chunks), usage)
	}
}

func TestChatStreamRequiresDoneSentinel(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(
				"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":null}]}\n\n",
			)),
			Request: request,
		}, nil
	})}
	endpoint, _ := url.Parse("https://provider.example")
	adapter, _ := New(endpoint, []byte("provider-key"), client)
	defer adapter.Close()
	_, err := adapter.ChatStream(context.Background(), provider.ChatCall{
		RequestID:     "req_1",
		ProviderModel: "gpt-test",
		Request: openaiapi.ChatCompletionRequest{
			Model: "chat", Stream: true,
			Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}},
		},
	}, func(semantic.Event) error { return nil })
	var classified *provider.Error
	if !errors.As(err, &classified) || !classified.Ambiguous {
		t.Fatalf("unexpected error: %#v", err)
	}
}

// The OpenAI family is the only one whose refusal can name the field it refused
// as unsupported, and that is the strongest evidence a capability probe can get
// without a baseline behind it. Everything else the family refuses with — a
// nonexistent model, a malformed body — stays unattributed.
func TestBadRequestRefusalKindComesFromTheUpstreamCode(t *testing.T) {
	for _, test := range []struct {
		status int
		body   string
		want   provider.RefusalKind
	}{
		{400, `{"error":{"message":"no","code":"unsupported_parameter","param":"image_url"}}`, provider.RefusalUnsupported},
		{400, `{"error":{"message":"no","code":"unsupported_value","param":"reasoning_effort"}}`, provider.RefusalUnsupported},
		{400, `{"error":{"message":"no","type":"invalid_request_error"}}`, provider.RefusalInvalid},
		// Not a refusal of the request body. ErrorBadRequest is the
		// fall-through of the status switch, so this arrives looking exactly
		// like a 400 and must not be read as one.
		{404, `{"error":{"message":"no","code":"model_not_found"}}`, provider.RefusalNone},
		// A body Halro could not read is not the upstream saying anything about
		// the request, so it names no kind rather than the weaker one. Same for
		// an envelope that parsed and carried no identifier.
		{400, `<html>bad gateway</html>`, provider.RefusalNone},
		{400, `{"error":{"message":"no"}}`, provider.RefusalNone},
		{429, `{"error":{"message":"busy","type":"rate_limit_error"}}`, provider.RefusalNone},
		{503, `{"error":{"message":"busy"}}`, provider.RefusalNone},
	} {
		client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body)), Header: make(http.Header), Request: request}, nil
		})}
		endpoint, _ := url.Parse("https://provider.example")
		adapter, err := New(endpoint, []byte("provider-key"), client)
		if err != nil {
			t.Fatal(err)
		}
		_, err = adapter.Chat(context.Background(), provider.ChatCall{
			RequestID: "req_1", ProviderModel: "gpt-test",
			Request: openaiapi.ChatCompletionRequest{Model: "chat", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}}},
		})
		adapter.Close()
		var classified *provider.Error
		if !errors.As(err, &classified) {
			t.Fatalf("status %d was not classified: %v", test.status, err)
		}
		if classified.Refusal != test.want {
			t.Fatalf("status %d body %s mapped to %q, want %q", test.status, test.body, classified.Refusal, test.want)
		}
	}
}

func TestUnaryOverloadCarriesRetryAfter(t *testing.T) {
	endpoint := &url.URL{Scheme: "https", Host: "api.openai.com"}
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Retry-After": []string{"11"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"server_is_overloaded"}}`)),
			Request:    request,
		}, nil
	})}
	adapter, err := New(endpoint, []byte("fixture-key"), client)
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Chat(context.Background(), provider.ChatCall{
		ProviderModel: "gpt-test",
		Request:       openaiapi.ChatCompletionRequest{Model: "public", Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hello")}}},
	})
	var upstream *provider.Error
	if !errors.As(err, &upstream) || upstream.StatusCode != http.StatusServiceUnavailable ||
		upstream.Class != provider.ErrorProvider5xx || upstream.Ambiguous || upstream.RetryAfter != 11*time.Second {
		t.Fatalf("classified error = %#v", upstream)
	}
}

func TestCatalogRequiresAnActualList(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":null}`, `{"data":[]}`} {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})}
		endpoint, _ := url.Parse("https://provider.example")
		adapter, err := New(endpoint, []byte("provider-key"), client)
		if err != nil {
			t.Fatal(err)
		}
		_, err = adapter.ListInvocationTargets(context.Background(), domain.TargetQuery{})
		probeErr := adapter.Probe(context.Background(), "")
		adapter.Close()
		if (probeErr == nil) != (err == nil) {
			t.Errorf("probe and listing disagree for %s: %v and %v", body, probeErr, err)
		}
		if (err == nil) != (body == `{"data":[]}`) {
			t.Errorf("list %s: %v", body, err)
		}
	}
}
