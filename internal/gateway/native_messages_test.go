package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/anthropicapi"
	"github.com/akz142857/Halro/internal/auth"
	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/semantic"
	"github.com/akz142857/Halro/internal/tokenguard"
	"github.com/akz142857/Halro/internal/usage"
)

type nativeMessagesFake struct {
	payload      []byte
	providerType domain.ProviderType
	// streamEvents overrides the default event script. Tests that care about
	// incremental text set it; the default deliberately keeps the
	// signature-only script the earlier suite used, so its coverage is unchanged.
	streamEvents []anthropicapi.RawStreamEvent
	tokenCount   []byte
	countCalls   int
	// ledgerState is the accounting state the fixture wired this fake into, so a
	// test can assert what the native path actually settled without every fixture
	// helper growing a return value for it.
	ledgerState *ledger.State
	ledgerLog   *ledger.Log
	// response and streamUsage override what the upstream reports, so a test can
	// exercise a usage shape the default script does not produce.
	response    []byte
	streamUsage *anthropicapi.Usage
	// holdStream keeps the stream open after its events until its context
	// ends, as an upstream still generating does.
	holdStream bool
}

func (fake *nativeMessagesFake) Type() string {
	if fake.providerType == "" {
		return string(domain.ProviderAnthropic)
	}
	return string(fake.providerType)
}
func (*nativeMessagesFake) Close() {}
func (*nativeMessagesFake) Chat(context.Context, provider.ChatCall) (openaiapi.ChatCompletionResponse, error) {
	return openaiapi.ChatCompletionResponse{}, errors.New("unexpected portable call")
}
func (*nativeMessagesFake) ChatStream(context.Context, provider.ChatCall, func(semantic.Event) error) (*openaiapi.Usage, error) {
	return nil, errors.New("unexpected portable stream")
}
func (*nativeMessagesFake) Embed(context.Context, provider.EmbeddingCall) (openaiapi.EmbeddingResponse, error) {
	return openaiapi.EmbeddingResponse{}, errors.New("unsupported")
}
func (fake *nativeMessagesFake) MessagesNative(_ context.Context, call provider.NativeMessageCall) (provider.NativeMessageResult, error) {
	fake.payload = append([]byte(nil), call.Payload...)
	if fake.response != nil {
		return provider.NativeMessageResult{Payload: append([]byte(nil), fake.response...)}, nil
	}
	return provider.NativeMessageResult{Payload: []byte(`{"id":"msg_provider","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"hidden","signature":"opaque-sig"},{"type":"text","text":"ok"}],"model":"claude-provider","stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":4,"output_tokens":1}}`)}, nil
}
func (fake *nativeMessagesFake) MessagesNativeStream(ctx context.Context, call provider.NativeMessageCall, emit func(anthropicapi.RawStreamEvent) error) (*anthropicapi.Usage, error) {
	fake.payload = append([]byte(nil), call.Payload...)
	events := fake.streamEvents
	if events == nil {
		events = []anthropicapi.RawStreamEvent{
			{Type: "message_start", Data: json.RawMessage(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-provider","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":2,"output_tokens":0}}}`)},
			{Type: "content_block_start", Data: json.RawMessage(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)},
			{Type: "content_block_delta", Data: json.RawMessage(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"opaque"}}`)},
			{Type: "content_block_stop", Data: json.RawMessage(`{"type":"content_block_stop","index":0}`)},
			{Type: "message_delta", Data: json.RawMessage(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`)},
			{Type: "message_stop", Data: json.RawMessage(`{"type":"message_stop"}`)},
		}
	}
	for _, event := range events {
		if err := emit(event); err != nil {
			return nil, err
		}
	}
	if fake.holdStream {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if fake.streamUsage != nil {
		return fake.streamUsage, nil
	}
	return &anthropicapi.Usage{InputTokens: 2, OutputTokens: 1}, nil
}

func (fake *nativeMessagesFake) CountTokensNative(_ context.Context, call provider.NativeMessageCall) (provider.NativeMessageResult, error) {
	fake.payload = append([]byte(nil), call.Payload...)
	fake.countCalls++
	payload := fake.tokenCount
	if payload == nil {
		payload = []byte(`{"input_tokens":42}`)
	}
	return provider.NativeMessageResult{Payload: payload}, nil
}

func newNativeMessagesFixture(t *testing.T) (*Service, *nativeMessagesFake, string, func()) {
	return newNativeMessagesFixtureForProfile(t, domain.ProfileAnthropicMessages)
}

func newNativeMessagesFixtureWithCapabilities(t *testing.T, adjust func(*provider.Capabilities)) (*Service, *nativeMessagesFake, string, func()) {
	return newNativeMessagesFixtureFull(t, domain.ProfileAnthropicMessages, adjust)
}

func newNativeMessagesFixtureForProfile(t *testing.T, profileID domain.ProviderProfileID, allowedBetas ...string) (*Service, *nativeMessagesFake, string, func()) {
	return newNativeMessagesFixtureFull(t, profileID, nil, allowedBetas...)
}

func newNativeMessagesFixtureFull(t *testing.T, profileID domain.ProviderProfileID, adjust func(*provider.Capabilities), allowedBetas ...string) (*Service, *nativeMessagesFake, string, func()) {
	return newNativeMessagesFixtureWithLedgerOptions(t, profileID, adjust, ledger.Options{ChainKey: testChainKey}, allowedBetas...)
}

// newNativeMessagesFixtureWithPrice wires a committed price version behind the
// native route, which is what production does and what the plain fixture — with
// no price selector at all — cannot exercise.
func newNativeMessagesFixtureWithPrice(t *testing.T, rate, fixed int64) (*Service, *nativeMessagesFake, string, func()) {
	t.Helper()
	selectedAt := time.Now().UTC()
	return newNativeMessagesFixtureWithServiceOptions(t, domain.ProfileAnthropicMessages, ServiceOptions{
		Pricing: &fakePricePinStore{price: domain.DeploymentPriceVersion{
			ID: "price_native", DeploymentID: "dep_route_native", Version: 1, Revision: 1,
			BillingMode: domain.BillingModeMetered, Currency: "USD", FormulaVersion: domain.PriceFormulaUSDTokensV1,
			InputMicrosPerMillion: rate, OutputMicrosPerMillion: rate, FixedRequestMicrosUSD: fixed,
			EffectiveFrom: selectedAt.Add(-time.Hour), CreatedBy: "test", CreatedAt: selectedAt.Add(-time.Hour),
			Source: domain.PriceSource{Type: domain.PriceSourceManual, Assurance: domain.PriceAssuranceAsserted,
				ReceivedAt: selectedAt.Add(-time.Hour), ContentSHA256: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				Reference: "test", AssertedWithoutArchive: true},
		}},
	})
}

func newNativeMessagesFixtureWithServiceOptions(t *testing.T, profileID domain.ProviderProfileID, options ServiceOptions) (*Service, *nativeMessagesFake, string, func()) {
	t.Helper()
	return newNativeMessagesFixtureComplete(t, profileID, nil, ledger.Options{ChainKey: testChainKey}, options)
}

func newNativeMessagesFixtureWithLedgerOptions(t *testing.T, profileID domain.ProviderProfileID, adjust func(*provider.Capabilities), options ledger.Options, allowedBetas ...string) (*Service, *nativeMessagesFake, string, func()) {
	t.Helper()
	return newNativeMessagesFixtureComplete(t, profileID, adjust, options, ServiceOptions{}, allowedBetas...)
}

func newNativeMessagesFixtureComplete(t *testing.T, profileID domain.ProviderProfileID, adjust func(*provider.Capabilities), options ledger.Options, serviceOptions ServiceOptions, allowedBetas ...string) (*Service, *nativeMessagesFake, string, func()) {
	t.Helper()
	service, fakes, key, closeFixture := newNativeMessagesFixtureTargets(t, profileID, adjust, options, serviceOptions, []string{"claude-provider"}, allowedBetas...)
	return service, fakes[0], key, closeFixture
}

// newNativeMessagesFixtureTargets puts one deployment per provider model behind
// the alias, in that order, each with its own fake so a test can tell which one
// served. The first keeps the identifiers the single-target fixture always had.
func newNativeMessagesFixtureTargets(t *testing.T, profileID domain.ProviderProfileID, adjust func(*provider.Capabilities), options ledger.Options, serviceOptions ServiceOptions, providerModels []string, allowedBetas ...string) (*Service, []*nativeMessagesFake, string, func()) {
	t.Helper()
	project := domain.Project{ID: "project_native", Name: "Native", Enabled: true, AllowedModels: []string{"claude"}, DailyBudgetMicrosUSD: 1000000, MaxInputTokens: 10000, MaxOutputTokens: 1000}
	plaintext, key, err := auth.GenerateGatewayKey(project.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := auth.NewSnapshot()
	if err := snapshot.Refresh(context.Background(), source{keys: []domain.GatewayKey{key}, projects: []domain.Project{project}}); err != nil {
		t.Fatal(err)
	}
	status := ledger.NewStatus()
	log, err := ledger.OpenWithOptions(filepath.Join(t.TempDir(), "native.wal"), status, options)
	if err != nil {
		t.Fatal(err)
	}
	state := ledger.NewState()
	accounting, err := budget.New(log, state, mustResolver(t, "UTC"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, _ := provider.BuiltinProfile(profileID)
	capabilities := domain.DefaultProviderCapabilitiesForProfile(manifest.ProviderType, profileID)
	registry := provider.NewRegistry()
	targetCapabilities := provider.Capabilities{Chat: true, Streaming: true, Tools: true, Reasoning: true, StreamUsage: true}
	if adjust != nil {
		adjust(&targetCapabilities)
	}
	fakes := make([]*nativeMessagesFake, 0, len(providerModels))
	for index, providerModel := range providerModels {
		fake := &nativeMessagesFake{providerType: manifest.ProviderType, ledgerState: state, ledgerLog: log}
		bridge, err := provider.NewLegacyAdapterBridge(fake, manifest, domain.EvidenceForCapabilities(capabilities, domain.EvidenceVerified))
		if err != nil {
			t.Fatal(err)
		}
		suffix := ""
		if index > 0 {
			suffix = "_" + strconv.Itoa(index)
		}
		if err := registry.Register(provider.Target{ID: "route_native" + suffix, DeploymentID: "dep_route_native" + suffix, ProviderID: "provider_native" + suffix, PublicModel: "claude", ProviderModel: providerModel, AccessSurface: manifest.AccessSurface, ProfileID: profileID, Adapter: bridge, Capabilities: targetCapabilities, AllowedAnthropicBetas: allowedBetas, InputMicrosPerMillion: 1000, OutputMicrosPerMillion: 1000}); err != nil {
			t.Fatal(err)
		}
		fakes = append(fakes, fake)
	}
	service, err := NewServiceWithOptions(snapshot, registry, accounting, serviceOptions)
	if err != nil {
		t.Fatal(err)
	}
	return service, fakes, plaintext, func() { _ = log.Close() }
}

// Outbound redaction refusing a response is Halro's verdict on work the
// provider already did and billed. Settling that attempt at zero released the
// reservation and recorded nothing, so a caller whose prompts reliably elicit
// matching output could spend the operator's upstream budget without any of it
// reaching the ledger or the project's daily total.
func TestNativeMessagesChargesProviderUsageWhenOutboundRedactionRefuses(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	fake.response = []byte(`{"id":"msg_provider","type":"message","role":"assistant","content":[{"type":"text","text":"the key is sk-ant-api03aaaaaaaaaaaaaaaaaaaa"}],"model":"claude-provider","stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":4,"output_tokens":1}}`)
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) {
		t.Fatalf("a refused response did not produce a gateway error: %v", err)
	}
	if gatewayErr.Code != "sensitive_output_detected" || gatewayErr.HTTPStatus != 422 {
		t.Fatalf("a policy refusal read as something else: code=%q status=%d", gatewayErr.Code, gatewayErr.HTTPStatus)
	}
	period := time.Now().UTC().Format("2006-01-02")
	balance := fake.ledgerState.Balance("project_native", period, testTimezoneVersion)
	if balance.InputTokens != 4 || balance.OutputTokens != 1 {
		t.Fatalf("a served attempt was refunded instead of charged: %#v", balance)
	}
	if balance.ReservedMicrosUSD != 0 {
		t.Fatalf("the reservation outlived the attempt: %#v", balance)
	}
}

func TestNativeMessagesPinsBedrockMantleAnthropicProfile(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixtureForProfile(t, domain.ProfileBedrockMantleAnthropicMessages)
	defer closeFixture()
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"hidden","signature":"mantle-sig"},{"type":"text","text":"safe projection"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request); err != nil {
		t.Fatal(err)
	}
	if fake.Type() != string(domain.ProviderBedrock) || !bytes.Contains(fake.payload, []byte(`"signature":"mantle-sig"`)) {
		t.Fatalf("Mantle native route changed identity or signature: type=%s payload=%s", fake.Type(), fake.payload)
	}
}

func TestNativeMessagesPreservesSignedThinkingAndPinsProfile(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	payload := []byte(`{"model":"claude","max_tokens":64,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"hidden","signature":"opaque-sig"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}]}`)
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	message, err := service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
	if err != nil {
		t.Fatal(err)
	}
	if message.Model != "claude" || !bytes.Contains(fake.payload, []byte(`"signature":"opaque-sig"`)) {
		t.Fatalf("message=%#v payload=%s", message, fake.payload)
	}
}

func TestNativeMessagesStreamPreservesRawSignatureEvent(t *testing.T) {
	service, _, key, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var signature bool
	var publicModel bool
	err = service.MessagesNativeStream(context.Background(), key, anthropicapi.SupportedVersion, nil, request, func(event anthropicapi.RawStreamEvent) error {
		if event.Type == "message_start" && bytes.Contains(event.Data, []byte(`"model":"claude"`)) && !bytes.Contains(event.Data, []byte("claude-provider")) {
			publicModel = true
		}
		if event.Type == "content_block_delta" && bytes.Contains(event.Data, []byte("opaque")) {
			signature = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !signature || !publicModel {
		t.Fatalf("signature=%v public_model=%v", signature, publicModel)
	}
}

func TestNativeMessagesStreamEstimatesInvalidFirstEvent(t *testing.T) {
	for _, tt := range []struct{ name, data string }{
		{"invalid envelope", `{"type":"message_start","message":{"id":"msg_1","api_key":"fixture"}}`},
		{"wrong message type", `{"type":"message_start","message":"invalid"}`},
		{"null message", `{"type":"message_start","message":null}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service, fake, key, closeFixture := newNativeMessagesFixtureWithPrice(t, 1_000_000, 0)
			defer closeFixture()
			fake.streamEvents = []anthropicapi.RawStreamEvent{{Type: "message_start", Data: json.RawMessage(tt.data)}}
			request, err := anthropicapi.DecodeMessageRequest(strings.NewReader(`{"model":"claude","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			err = service.MessagesNativeStream(t.Context(), key, anthropicapi.SupportedVersion, nil, request, func(anthropicapi.RawStreamEvent) error {
				t.Fatal("invalid first event reached the caller")
				return nil
			})
			events := settlementsInLog(t, fake.ledgerLog)
			if err == nil || len(events) != 1 || fake.ledgerState.PendingReservations() != 0 {
				t.Fatalf("err=%v settlements=%d pending=%d", err, len(events), fake.ledgerState.PendingReservations())
			}
			e := events[0]
			if !e.Ambiguous || !e.TokenEstimated || !e.CostEstimated || e.ProviderInputTokens <= 0 ||
				e.ProviderOutputTokens != request.MaxTokens || *e.CommittedMicrosUSD != e.ProviderInputTokens+request.MaxTokens {
				t.Fatalf("unexpected settlement: %+v", e)
			}
		})
	}
}

// A secret in metadata is precisely the case the portable projection could not
// see: it assigned projection.Metadata = nil before inspecting, so the field
// reached the provider unread. This is the regression test for that hole, and
// it is the reason the accepted-field set can now grow safely.
func TestNativeMessagesInspectsFieldsOutsideThePortableProjection(t *testing.T) {
	// A Gateway Key is the sharpest case available. The envelope's own
	// credential guard (containsCredentialField) keys off sk-/AKIA/AIza/bearer
	// prefixes and does not know the gw_ shape, so this value clears that guard
	// and only the redaction walk can stop it — and metadata is exactly what
	// the old projection discarded before walking.
	gatewayKey := "gw_" + strings.Repeat("A", 44)
	for _, testCase := range []struct {
		name string
		body string
	}{
		{"metadata", `{"model":"claude","max_tokens":64,"metadata":{"user_id":"` + gatewayKey + `"},"messages":[{"role":"user","content":"hi"}]}`},
		{"thinking config", `{"model":"claude","max_tokens":64,"thinking":{"type":"enabled","note":"` + gatewayKey + `"},"messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			service, fake, key, closeFixture := newNativeMessagesFixture(t)
			defer closeFixture()
			request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(testCase.body))
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
			// Assert the specific code, not merely that something failed: an
			// unrelated error would otherwise let this test pass against the
			// very projection it exists to rule out.
			var gatewayErr *Error
			if !errors.As(err, &gatewayErr) || gatewayErr.Code != "sensitive_data_detected" {
				t.Fatalf("want sensitive_data_detected, got %v (payload=%s)", err, fake.payload)
			}
		})
	}
}

// The widened walk must not start rejecting ordinary requests: a metadata block
// with nothing secret in it is the control for the test above.
func TestNativeMessagesAcceptsBenignMetadata(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"metadata":{"user_id":"tenant-42"},"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(fake.payload, []byte(`"user_id":"tenant-42"`)) {
		t.Fatalf("metadata did not survive to the provider: payload=%s", fake.payload)
	}
}

// mustResolver pins the accounting timezone for a test. Period boundaries are
// the subject of the assertions here, so the zone is stated rather than
// inherited from whatever the host is set to.
func mustResolver(t *testing.T, timezone string) *budget.PeriodResolver {
	t.Helper()
	resolver, err := budget.NewFixedPeriodResolver(timezone)
	if err != nil {
		t.Fatalf("resolver for %s: %v", timezone, err)
	}
	return resolver
}

// A beta token is a request for behaviour Halro has not modelled, so it travels
// only when the connection has been configured to accept that exact token.
func TestNativeMessagesGatesAnthropicBetasOnTheConnectionAllowlist(t *testing.T) {
	const accepted = "context-management-2025-06-27"
	body := `{"model":"claude","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`

	t.Run("token absent from the allowlist is refused", func(t *testing.T) {
		service, fake, key, closeFixture := newNativeMessagesFixture(t)
		defer closeFixture()
		request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, []string{accepted}, request)
		var gatewayErr *Error
		if !errors.As(err, &gatewayErr) || gatewayErr.Code != "unsupported_feature" {
			t.Fatalf("want unsupported_feature, got %v", err)
		}
		if fake.payload != nil {
			t.Fatalf("provider was called despite the refusal: %s", fake.payload)
		}
	})

	t.Run("token on the allowlist reaches the provider", func(t *testing.T) {
		service, fake, key, closeFixture := newNativeMessagesFixtureForProfile(t, domain.ProfileAnthropicMessages, accepted)
		defer closeFixture()
		request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, []string{accepted}, request); err != nil {
			t.Fatal(err)
		}
		if fake.payload == nil {
			t.Fatal("provider was not called")
		}
	})
}

// The fixture's provider model is one the sampling table has not met, so it
// stands for every Claude model since Opus 4.7: a sampling member is refused
// before the provider is called rather than forwarded into an upstream 400.
func TestNativeMessagesRefusesSamplingTheClaudeModelRejects(t *testing.T) {
	for _, member := range []string{`"temperature":0.2`, `"top_p":0.9`, `"top_k":5`} {
		t.Run(member, func(t *testing.T) {
			service, fake, key, closeFixture := newNativeMessagesFixture(t)
			defer closeFixture()
			request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,` + member + `,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
			var gatewayErr *Error
			if !errors.As(err, &gatewayErr) || gatewayErr.Code != "unsupported_feature" {
				t.Fatalf("want unsupported_feature, got %v", err)
			}
			name := strings.Trim(strings.SplitN(member, ":", 2)[0], `"`)
			if !strings.Contains(gatewayErr.Message, name) {
				t.Fatalf("refusal does not name %s: %q", name, gatewayErr.Message)
			}
			if fake.payload != nil {
				t.Fatalf("provider was called despite the refusal: %s", fake.payload)
			}
		})
	}
}

// Two deployments behind one alias can be different Claude generations, which
// is why the refusal is judged per target: the one that accepts the member
// serves, whichever order the route lists them in, and the route is refused
// only when none does.
func TestNativeMessagesRoutesSamplingToTheDeploymentThatAcceptsIt(t *testing.T) {
	body := `{"model":"claude","max_tokens":64,"temperature":0.2,"messages":[{"role":"user","content":"hi"}]}`
	for _, testCase := range []struct {
		name   string
		models []string
		served int
	}{
		{"refusing deployment first", []string{"claude-opus-4-7", "claude-sonnet-4-6"}, 1},
		{"accepting deployment first", []string{"claude-sonnet-4-6", "claude-opus-4-7"}, 0},
		{"no deployment accepts", []string{"claude-opus-4-7", "claude-opus-5-5"}, -1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			service, fakes, key, closeFixture := newNativeMessagesFixtureTargets(t, domain.ProfileAnthropicMessages, nil, ledger.Options{ChainKey: testChainKey}, ServiceOptions{}, testCase.models)
			defer closeFixture()
			request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(body))
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
			if testCase.served < 0 {
				var gatewayErr *Error
				if !errors.As(err, &gatewayErr) || gatewayErr.Code != "unsupported_feature" {
					t.Fatalf("want unsupported_feature, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			for index, fake := range fakes {
				if called := fake.payload != nil; called != (index == testCase.served) {
					t.Fatalf("deployment %d (%s) called=%v, want only deployment %d", index, testCase.models[index], called, testCase.served)
				}
			}
		})
	}
}

// An explicit null decodes to the same nil as an absent member, but native mode
// forwards the bytes, so the key reaches the upstream either way.
func TestNativeMessagesJudgesAnExplicitNullSamplingMember(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"temperature":null,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) || gatewayErr.Code != "unsupported_feature" {
		t.Fatalf("want unsupported_feature, got %v", err)
	}
	if fake.payload != nil {
		t.Fatalf("provider was called despite the refusal: %s", fake.payload)
	}
}

// count_tokens samples nothing, so a caller reusing its Messages body is not
// refused for the sampling members in it.
func TestMessagesCountTokensDoesNotJudgeSampling(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","temperature":0.2,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.MessagesCountTokens(context.Background(), key, anthropicapi.SupportedVersion, nil, request); err != nil {
		t.Fatal(err)
	}
	if fake.countCalls != 1 {
		t.Fatalf("count_tokens calls = %d", fake.countCalls)
	}
}

// textStreamEvents is a native stream that actually carries text, which the
// repository's only native streaming test never did.
func textStreamEvents(index int, deltas ...string) []anthropicapi.RawStreamEvent {
	events := []anthropicapi.RawStreamEvent{
		{Type: "message_start", Data: json.RawMessage(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-provider","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":2,"output_tokens":0}}}`)},
		{Type: "content_block_start", Data: json.RawMessage(`{"type":"content_block_start","index":` + strconv.Itoa(index) + `,"content_block":{"type":"text","text":""}}`)},
	}
	for _, delta := range deltas {
		encoded, _ := json.Marshal(delta)
		events = append(events, anthropicapi.RawStreamEvent{Type: "content_block_delta", Data: json.RawMessage(`{"type":"content_block_delta","index":` + strconv.Itoa(index) + `,"delta":{"type":"text_delta","text":` + string(encoded) + `}}`)})
	}
	return append(events,
		anthropicapi.RawStreamEvent{Type: "content_block_stop", Data: json.RawMessage(`{"type":"content_block_stop","index":` + strconv.Itoa(index) + `}`)},
		anthropicapi.RawStreamEvent{Type: "message_delta", Data: json.RawMessage(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`)},
		anthropicapi.RawStreamEvent{Type: "message_stop", Data: json.RawMessage(`{"type":"message_stop"}`)},
	)
}

// Native streaming refused every delta that carried text. The gate compared the
// stream redactor's output against the fragment that produced it, and that
// redactor withholds a trailing suffix by design, so the two could never be
// equal. Only signature_delta — which carries no text — got through, and that is
// all the old test used, so the mode looked healthy while being unusable.
func TestNativeMessagesStreamDeliversTextDeltas(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		deltas []string
	}{
		{"short", []string{"hi"}},
		{"multiple fragments", []string{"the quick ", "brown fox ", "jumps"}},
		{"longer than the withheld window", []string{strings.Repeat("lorem ipsum ", 400)}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			service, fake, key, closeFixture := newNativeMessagesFixture(t)
			defer closeFixture()
			fake.streamEvents = textStreamEvents(0, testCase.deltas...)
			request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			var seen []anthropicapi.RawStreamEvent
			err = service.MessagesNativeStream(context.Background(), key, anthropicapi.SupportedVersion, nil, request, func(event anthropicapi.RawStreamEvent) error {
				seen = append(seen, anthropicapi.RawStreamEvent{Type: event.Type, Data: append(json.RawMessage(nil), event.Data...)})
				return nil
			})
			if err != nil {
				t.Fatalf("stream failed: %v", err)
			}
			if len(seen) != len(fake.streamEvents) {
				t.Fatalf("delivered %d of %d events: %#v", len(seen), len(fake.streamEvents), seen)
			}
			// Byte identity, not merely arrival: native mode's contract is that the
			// provider's own event bytes reach the client unaltered.
			for index, event := range fake.streamEvents {
				if event.Type == "message_start" {
					continue // the public model alias is substituted here by design
				}
				if !bytes.Equal(seen[index].Data, event.Data) {
					t.Fatalf("event %d changed:\n got %s\nwant %s", index, seen[index].Data, event.Data)
				}
			}
		})
	}
}

// The withheld window exists so a secret split across two chunks cannot be
// delivered half-inspected. Holding each event until its text is confirmed is
// what makes that window load-bearing rather than merely present: neither half
// of the key may be emitted.
func TestNativeMessagesStreamWithholdsASecretSplitAcrossDeltas(t *testing.T) {
	gatewayKey := "gw_" + strings.Repeat("A", 44)
	service, fake, key, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	fake.streamEvents = textStreamEvents(0, "here it is: "+gatewayKey[:20], gatewayKey[20:]+" done")
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var delivered []byte
	err = service.MessagesNativeStream(context.Background(), key, anthropicapi.SupportedVersion, nil, request, func(event anthropicapi.RawStreamEvent) error {
		delivered = append(delivered, event.Data...)
		return nil
	})
	if err == nil {
		t.Fatal("want the split secret to fail the stream")
	}
	// The events before the block's text are unaffected, so their arrival is what
	// distinguishes "held back the secret" from "never started the stream".
	if !bytes.Contains(delivered, []byte("message_start")) {
		t.Fatalf("the stream never started, so nothing was actually withheld: %s", delivered)
	}
	if bytes.Contains(delivered, []byte(gatewayKey[:20])) || bytes.Contains(delivered, []byte(gatewayKey[20:])) {
		t.Fatalf("a fragment of the key was delivered: %s", delivered)
	}
}

// count_tokens is not billed by Anthropic and is settled at zero here, but it is
// a real provider call and has to leave the same trail every other one does.
func TestMessagesCountTokensCallsTheProviderAndSettlesAtZero(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	count, err := service.MessagesCountTokens(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
	if err != nil {
		t.Fatal(err)
	}
	if count.InputTokens != 42 || fake.countCalls != 1 {
		t.Fatalf("count=%#v calls=%d", count, fake.countCalls)
	}
	// Only the upstream model identifier is substituted; nothing else is touched,
	// and in particular no stream flag is invented for an endpoint without one.
	if !bytes.Contains(fake.payload, []byte(`"model":"claude"`)) || bytes.Contains(fake.payload, []byte(`"stream"`)) {
		t.Fatalf("payload was re-authored: %s", fake.payload)
	}
}

// count_tokens prepares no tokens, so an ordinary metered price derives a zero
// reservation — which the Ledger refuses for a metered lease — and a zero
// settlement, which the frozen snapshot refuses whenever the price carries a
// fixed per-request fee. The endpoint was unusable on any priced deployment: the
// first shape 503s before the provider is called, the second strands the lease
// for the life of the process.
func TestMessagesCountTokensRunsUnderEveryMeteredPriceShape(t *testing.T) {
	for _, test := range []struct {
		name      string
		rate      int64
		fixed     int64
		committed int64
	}{
		// Anthropic does not bill count_tokens, so a per-token price charges
		// nothing for it. A fixed per-request fee is a different statement — this
		// is a request to the deployment — and is owed.
		{"per token", 1_000_000, 0, 0},
		{"per token with request fee", 1_000_000, 250, 250},
		{"request fee only", 0, 250, 250},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, fake, key, closeFixture := newNativeMessagesFixtureWithPrice(t, test.rate, test.fixed)
			defer closeFixture()
			request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			count, err := service.MessagesCountTokens(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
			if err != nil {
				t.Fatalf("count_tokens failed on a priced deployment: %v", err)
			}
			if count.InputTokens != 42 {
				t.Fatalf("count=%#v", count)
			}
			period := time.Now().UTC().Format("2006-01-02")
			balance := fake.ledgerState.Balance("project_native", period, testTimezoneVersion)
			if balance.CommittedMicrosUSD != test.committed || balance.ReservedMicrosUSD != 0 {
				t.Fatalf("balance=%#v want committed=%d", balance, test.committed)
			}
			if fake.ledgerState.PendingReservations() != 0 {
				t.Fatalf("the count_tokens lease was stranded: pending=%d", fake.ledgerState.PendingReservations())
			}
		})
	}
}

func TestMessagesCountTokensQuotesOnlyTheFixedFeeToTokenGuard(t *testing.T) {
	service, fake, plaintext, closeFixture := newNativeMessagesFixtureWithPrice(t, 1_000_000, 5)
	defer closeFixture()
	service.pricing.(*fakePricePinStore).price.CacheWriteLongMicrosPerMillion = 100_000_000
	now := time.Now().UTC().Truncate(time.Minute).Add(30 * time.Second)
	service.now = func() time.Time { return now }
	principal, err := service.auth.Authenticate(plaintext, now)
	if err != nil {
		t.Fatal(err)
	}
	project := principal.Project
	project.TokenGuardPolicyID = "guard_cost"
	err = service.auth.Refresh(context.Background(), source{keys: []domain.GatewayKey{principal.Key}, projects: []domain.Project{project}})
	if err != nil {
		t.Fatal(err)
	}
	service.tokenGuard, err = tokenguard.New([]domain.TokenGuardPolicy{{
		ID: "guard_cost", Name: "cost", Enabled: true, Action: "temporary_block",
		CostMicrosPerMinute: 50, MinimumSamples: 2, ViolationsBeforeBlock: 2,
		BlockTTL: time.Minute, Cooldown: 30 * time.Second, Revision: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := service.MessagesCountTokens(context.Background(), plaintext, anthropicapi.SupportedVersion, nil, request); err != nil {
			t.Fatal(err)
		}
	}
	if fake.countCalls != 2 {
		t.Fatalf("provider token count calls=%d, want 2", fake.countCalls)
	}
}

// The Mantle profile shares the Messages wire format but its count_tokens
// surface is not established, and guessing would send a prompt at an endpoint
// nobody verified.
func TestMessagesCountTokensRefusesBedrockMantle(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixtureForProfile(t, domain.ProfileBedrockMantleAnthropicMessages)
	defer closeFixture()
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.MessagesCountTokens(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) || gatewayErr.Code != "unsupported_feature" {
		t.Fatalf("want unsupported_feature, got %v", err)
	}
	if fake.countCalls != 0 {
		t.Fatal("the provider was called despite the refusal")
	}
}

// Requirements derived from a native request were dead code: the native path
// never filtered on them, so a structured-output request could reach a target
// whose ceiling has no JSON mode.
func TestNativeMessagesFiltersOnRequirementsDerivedFromTheRequest(t *testing.T) {
	service, fake, key, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	// The fixture registers a target without StructuredOutputs.
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"output_config":{"format":{"type":"json_schema","name":"invoice","schema":{"type":"object"}}},"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) || gatewayErr.Code != "unsupported_feature" {
		t.Fatalf("want unsupported_feature, got %v", err)
	}
	if fake.payload != nil {
		t.Fatalf("provider was called despite the missing capability: %s", fake.payload)
	}
}

// A provider-executed tool means the upstream makes its own network calls,
// outside SafeTransport's host allowlist. It is admitted by the connection's
// capability, not by whether the decoder recognises the tool type.
func TestNativeMessagesGatesProviderExecutedToolsOnTheConnectionCapability(t *testing.T) {
	body := `{"model":"claude","max_tokens":64,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"hi"}]}`
	t.Run("refused when the connection does not declare it", func(t *testing.T) {
		service, fake, key, closeFixture := newNativeMessagesFixture(t)
		defer closeFixture()
		request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
		var gatewayErr *Error
		if !errors.As(err, &gatewayErr) || gatewayErr.Code != "unsupported_feature" {
			t.Fatalf("want unsupported_feature, got %v", err)
		}
		if fake.payload != nil {
			t.Fatalf("provider was called despite the missing capability: %s", fake.payload)
		}
	})
	t.Run("reaches the provider when it does", func(t *testing.T) {
		service, fake, key, closeFixture := newNativeMessagesFixtureWithCapabilities(t, func(capabilities *provider.Capabilities) {
			capabilities.ProviderExecutedTools = true
		})
		defer closeFixture()
		request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request); err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(fake.payload, []byte(`"web_search_20250305"`)) {
			t.Fatalf("tool did not reach the provider: %s", fake.payload)
		}
	})
}

// Anthropic reports input_tokens net of both cache tiers. The native path used
// to copy that field straight onto the settlement, so a request whose prompt was
// almost entirely served from cache was recorded as the few tokens that were
// not, with no cache tiers at all — the ledger lost the prompt and the
// Deployment's cache-read rate never applied to anything.
func TestNativeMessagesSettlesTheWholePromptAcrossCacheTiers(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "unary"
		if streaming {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			service, fake, key, closeFixture := newNativeMessagesFixtureWithPrice(t, 1_000_000, 2)
			pricing := service.pricing.(*fakePricePinStore)
			pricing.price.CachedInputMicrosPerMillion = 100_000
			pricing.price.CacheWriteMicrosPerMillion = 2_000_000
			pricing.price.CacheWriteLongMicrosPerMillion = 3_000_000
			defer closeFixture()
			fake.response = []byte(`{"id":"msg_provider","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-provider","stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":5,"cache_read_input_tokens":90,"cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3},"output_tokens":1}}`)
			fake.streamUsage = &anthropicapi.Usage{InputTokens: 5, CacheReadInputTokens: 90, CacheCreationInputTokens: 5, OutputTokens: 1,
				CacheCreation: &anthropicapi.CacheCreationDetails{Ephemeral5mInputTokens: 2, Ephemeral1hInputTokens: 3}}
			body := `{"model":"claude","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
			if streaming {
				body = `{"model":"claude","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(body))
			if err != nil {
				t.Fatal(err)
			}
			if streaming {
				err = service.MessagesNativeStream(context.Background(), key, anthropicapi.SupportedVersion, nil, request, func(anthropicapi.RawStreamEvent) error { return nil })
			} else {
				_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
			}
			if err != nil {
				t.Fatal(err)
			}
			period := time.Now().UTC().Format("2006-01-02")
			balance := fake.ledgerState.Balance("project_native", period, testTimezoneVersion)
			// 5 ordinary + 9 read + 4 short writes + 9 long writes + 1 output + 2 fixed.
			if balance.InputTokens != 100 || balance.OutputTokens != 1 || balance.CommittedMicrosUSD != 30 || balance.ReservedMicrosUSD != 0 {
				t.Fatalf("balance=%#v", balance)
			}
		})
	}
}

func TestNativeMessagesCostEstimateReachesDashboard(t *testing.T) {
	const reportedUsage = `,"usage":{"input_tokens":2,"output_tokens":1,"cache_creation_input_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":1,"ephemeral_1h_input_tokens":0}}`
	const totalOnly = `,"usage":{"input_tokens":2,"output_tokens":1,"cache_creation_input_tokens":1}`
	for _, tc := range []struct {
		name           string
		usageJSON      string
		explicit       bool
		longRate       int64
		costEstimated  bool
		tokenEstimated bool
		reportedCost   int64
	}{
		{name: "migrated rates", usageJSON: reportedUsage, longRate: 1_000_000, costEstimated: true, reportedCost: 6},
		{name: "explicit equal rates", usageJSON: reportedUsage, longRate: 1_000_000, explicit: true, reportedCost: 6},
		{name: "explicit rates with unknown split", usageJSON: totalOnly, longRate: 2_000_000, explicit: true, costEstimated: true, reportedCost: 6},
		{name: "absent usage", longRate: 1_000_000, explicit: true, costEstimated: true, tokenEstimated: true},
		{name: "null usage", usageJSON: `,"usage":null`, longRate: 1_000_000, explicit: true, costEstimated: true, tokenEstimated: true},
		{name: "empty usage", usageJSON: `,"usage":{}`, longRate: 1_000_000, explicit: true, costEstimated: true, tokenEstimated: true},
		{name: "explicit zero usage", usageJSON: `,"usage":{"input_tokens":0,"output_tokens":0}`, longRate: 1_000_000, explicit: true, reportedCost: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, fake, key, closeFixture := newNativeMessagesFixtureWithPrice(t, 1_000_000, 2)
			defer closeFixture()
			price := &service.pricing.(*fakePricePinStore).price
			price.CacheWriteMicrosPerMillion, price.CacheWriteLongMicrosPerMillion = 1_000_000, tc.longRate
			price.CacheWriteRateEvidence = domain.CacheWriteRateEvidence{ShortExplicit: tc.explicit, LongExplicit: tc.explicit}
			fake.response = []byte(`{"id":"msg_provider","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-provider","stop_reason":"end_turn"` + tc.usageJSON + `}`)
			request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request); err != nil {
				t.Fatal(err)
			}
			aggregate := newUsageAggregateForTest(t)
			var settled ledger.Event
			if _, err := fake.ledgerLog.Replay(ledger.Watermark{}, func(record ledger.Record) error {
				if record.Event.Kind == ledger.EventAttemptSettled {
					settled = record.Event
				}
				return aggregate.Apply(record)
			}); err != nil {
				t.Fatal(err)
			}
			if settled.CommittedMicrosUSD == nil || settled.CostEstimated != tc.costEstimated || settled.TokenEstimated != tc.tokenEstimated {
				t.Fatalf("settlement = %+v", settled)
			}
			total := *settled.CommittedMicrosUSD
			if (!tc.tokenEstimated && total != tc.reportedCost) ||
				(tc.reportedCost > 2 && settled.TokenUsageSource != ledger.TokenUsageSourceProvider) ||
				(tc.tokenEstimated && (total <= 2 || settled.TokenUsageSource != ledger.TokenUsageSourceEstimate)) {
				t.Fatalf("settlement = %+v, cost = %d", settled, total)
			}
			dashboard, err := aggregate.Dashboard(settled.OccurredAt, usage.Period{ID: settled.PeriodID, TimezoneVersion: settled.PeriodTimezoneVersion})
			if err != nil {
				t.Fatal(err)
			}
			wantEstimated := int64(0)
			if tc.costEstimated {
				wantEstimated = total
			}
			if len(dashboard.Hourly) != 1 || dashboard.Hourly[0].EstimatedCostMicrosUSD != wantEstimated ||
				dashboard.Today.CostMicrosUSD != total || dashboard.Today.EstimatedCostMicrosUSD != wantEstimated {
				t.Fatalf("today = %+v, hourly = %+v", dashboard.Today, dashboard.Hourly)
			}
		})
	}
}

// budgetedFaultDurability lets a fixed number of durable writes through and
// fails the rest, so a test can pick the exact accounting stage that breaks.
type budgetedFaultDurability struct {
	file   *os.File
	allow  int
	writes int
}

func (d *budgetedFaultDurability) Write(payload []byte) (int, error) {
	d.writes++
	if d.writes > d.allow {
		return 0, syscall.ENOSPC
	}
	return d.file.Write(payload)
}

func (d *budgetedFaultDurability) Sync() error { return d.file.Sync() }

// A fatal pre-provider failure on the native path must reach the client with
// its own status and code. These errors used to funnel through
// mapProviderError and arrive as a generic 502 provider_error, so a policy or
// accounting refusal read as a provider outage — inviting retries of requests
// that must not be retried, against a provider that was never unhealthy.
//
// The one allowed durable write is the request-accepted event; the attempt
// reservation is the write that fails, which makes startAttempt — not
// beginRequestRun — the stage that errors. That placement is what the test is
// about: beginRequestRun's error already returned unmapped.
func TestNativeMessagesKeepFatalPreProviderErrorStatus(t *testing.T) {
	for name, streaming := range map[string]bool{"messages": false, "stream": true} {
		t.Run(name, func(t *testing.T) {
			options := ledger.Options{ChainKey: testChainKey, MaxBatch: 1,
				WrapDurability: func(file *os.File) ledger.DurabilityWriter {
					return &budgetedFaultDurability{file: file, allow: 1}
				},
			}
			service, fake, key, closeFixture := newNativeMessagesFixtureWithLedgerOptions(t, domain.ProfileAnthropicMessages, nil, options)
			defer closeFixture()
			body := `{"model":"claude","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
			if streaming {
				body = `{"model":"claude","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(body))
			if err != nil {
				t.Fatal(err)
			}
			if streaming {
				err = service.MessagesNativeStream(context.Background(), key, anthropicapi.SupportedVersion, nil, request, func(anthropicapi.RawStreamEvent) error { return nil })
			} else {
				_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
			}
			var gatewayErr *Error
			if !errors.As(err, &gatewayErr) {
				t.Fatalf("expected a gateway error, got %v", err)
			}
			if gatewayErr.Code != "accounting_unavailable" || gatewayErr.HTTPStatus != 503 {
				t.Fatalf("fatal pre-provider error lost its mapping: code=%q status=%d", gatewayErr.Code, gatewayErr.HTTPStatus)
			}
			if fake.payload != nil {
				t.Fatal("a request that failed accounting reached the provider")
			}
		})
	}
}

// The native Messages stream does not pass through generateStream, so it is
// held to the Project's max_stream_duration on its own.
func TestNativeMessagesStreamEndsAtTheProjectsMaxStreamDuration(t *testing.T) {
	service, fake, _, closeFixture := newNativeMessagesFixture(t)
	defer closeFixture()
	fake.holdStream = true
	project := domain.Project{ID: "project_native", Name: "Native", Enabled: true, AllowedModels: []string{"claude"},
		DailyBudgetMicrosUSD: 1000000, MaxInputTokens: 10000, MaxOutputTokens: 1000, MaxStreamDuration: 100 * time.Millisecond}
	plaintext, key, err := auth.GenerateGatewayKey(project.ID, "stream-limit", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.auth.Refresh(context.Background(), source{keys: []domain.GatewayKey{key}, projects: []domain.Project{project}}); err != nil {
		t.Fatal(err)
	}
	request, err := anthropicapi.DecodeMessageRequest(bytes.NewBufferString(`{"model":"claude","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := time.Now()
	err = service.MessagesNativeStream(ctx, plaintext, anthropicapi.SupportedVersion, nil, request, func(anthropicapi.RawStreamEvent) error { return nil })
	if took := time.Since(started); err == nil || took > 5*time.Second {
		t.Fatalf("a native stream past its Project's 100ms limit ran %s and ended with %v", took, err)
	}
}

func TestNativeMessagesChoosesOnlyCompatibleThinkingModes(t *testing.T) {
	for _, tt := range []struct {
		name, settings string
		models         []string
		served         int
	}{
		{"adaptive", `"thinking":{"type":"adaptive"}`, []string{"claude-fable-5-2"}, 0},
		{"disabled fallback", `"thinking":{"type":"disabled"}`, []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}, 2},
		{"disabled refused", `"thinking":{"type":"disabled"}`, []string{"claude-fable-5", "claude-fable-5-1", "claude-fable-5-2"}, -1},
		{"between tools", `"thinking":{"type":"between_tools"},"output_config":{"effort":"high"}`, []string{"claude-opus-5-5", "claude-sonnet-5-5"}, 1},
		{"between tools max", `"thinking":{"type":"between_tools"},"output_config":{"effort":"max"}`, []string{"claude-sonnet-5-5"}, -1},
		{"disabled xhigh", `"thinking":{"type":"disabled"},"output_config":{"effort":"xhigh"}`, []string{"claude-haiku-5-5"}, -1},
		{"manual budget", `"thinking":{"type":"enabled","budget_tokens":20}`, []string{"claude-haiku-5-5"}, -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service, fakes, key, closeFixture := newNativeMessagesFixtureTargets(t, domain.ProfileAnthropicMessages, nil, ledger.Options{ChainKey: testChainKey}, ServiceOptions{}, tt.models)
			defer closeFixture()
			request, err := anthropicapi.DecodeMessageRequest(strings.NewReader(`{"model":"claude","max_tokens":64,` + tt.settings + `,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.MessagesNative(context.Background(), key, anthropicapi.SupportedVersion, nil, request)
			var ge *Error
			if tt.served < 0 {
				if !errors.As(err, &ge) || ge.Code != "unsupported_feature" {
					t.Fatalf("expected rejection, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			for i, f := range fakes {
				if (f.payload != nil) != (i == tt.served) {
					t.Errorf("unexpected routing to %s: %s", tt.models[i], f.payload)
				}
			}
		})
	}
}
