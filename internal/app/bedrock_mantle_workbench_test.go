package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akz142857/Halro/internal/auth"
	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/gateway"
	"github.com/akz142857/Halro/internal/gatewayapi"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/modelcatalog"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
)

type mantleWorkbenchSource struct {
	project domain.Project
	key     domain.GatewayKey
}

func (s mantleWorkbenchSource) ListProjects(context.Context) ([]domain.Project, error) {
	return []domain.Project{s.project}, nil
}
func (s mantleWorkbenchSource) ListGatewayKeys(context.Context) ([]domain.GatewayKey, error) {
	return []domain.GatewayKey{s.key}, nil
}

// Exercise the real workbench, gateway, profile, adapter, renderer and ledger.
// Only the provider HTTP transport is replaced.
func mantleWorkbench(t *testing.T, transport http.RoundTripper, profile domain.ProviderProfileID) (*Runtime, string, *ledger.Log) {
	t.Helper()
	endpoint, _ := url.Parse("https://bedrock-mantle.us-east-2.api.aws")
	instance := domain.ProviderInstance{ID: "prov_test", Type: domain.ProviderBedrock, BaseURL: endpoint.String(), AccessSurface: domain.SurfaceBedrockMantle, CredentialScheme: domain.CredentialBedrockAPIKey, ProfileID: profile, CredentialID: "cred_test"}
	binding := domain.ProviderProfileBinding{ID: domain.DefaultProviderProfileBindingID(instance.ID, profile), ProviderID: instance.ID, ProfileID: profile, AccessSurface: instance.AccessSurface, CredentialScheme: instance.CredentialScheme, Enabled: true, Capabilities: domain.DefaultProviderCapabilitiesForProfile(instance.Type, profile)}
	adapter, err := newProviderBindingAdapterWithClient(instance, binding, endpoint, []byte("fixture"), &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adapter.Close)
	manifest, _ := provider.BuiltinProfile(profile)
	bridge, err := provider.NewLegacyAdapterBridge(adapter, manifest, nil)
	if err != nil {
		t.Fatal(err)
	}
	model := "openai.gpt-5.6-sol"
	if profile == domain.ProfileBedrockMantleResponses || profile == domain.ProfileBedrockMantleChat {
		model = "openai.gpt-oss-20b"
	}
	unasked := reasonsUnasked(modelcatalog.Builtin(), instance, domain.Deployment{ProfileID: profile, ProviderModel: model})
	if profile == domain.ProfileBedrockMantleOpenAIResponses && !unasked {
		t.Fatal("missing Mantle Sol reasoning metadata")
	}
	registry := provider.NewRegistry()
	if err := registry.Register(provider.Target{ID: "t_test", DeploymentID: "dep_test", Adapter: bridge, Capabilities: bridge.Capabilities(), PublicModel: "responses-sol", ProviderModel: model, ReasonsUnasked: unasked, InputMicrosPerMillion: 1000000, OutputMicrosPerMillion: 2000000}); err != nil {
		t.Fatal(err)
	}
	project := domain.Project{ID: "project_test", Name: "test", Enabled: true, AllowedModels: []string{"responses-sol"}, DailyBudgetMicrosUSD: 100000, MaxInputTokens: 10000, MaxOutputTokens: 16384}
	token, key, err := auth.GenerateGatewayKey(project.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	key.Scopes = []domain.GatewayScope{domain.GatewayScopeInference}
	snapshot := auth.NewSnapshot()
	if err := snapshot.Refresh(context.Background(), mantleWorkbenchSource{project, key}); err != nil {
		t.Fatal(err)
	}
	log, err := ledger.OpenWithOptions(filepath.Join(t.TempDir(), "usage.wal"), ledger.NewStatus(), ledger.Options{ChainKey: bytes.Repeat([]byte{0x24}, 32), MaxBatch: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	periods, err := budget.NewFixedPeriodResolver("UTC")
	if err != nil {
		t.Fatal(err)
	}
	accounting, err := budget.New(log, ledger.NewState(), periods)
	if err != nil {
		t.Fatal(err)
	}
	service, err := gateway.NewService(snapshot, registry, accounting)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := gatewayapi.New(service, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return &Runtime{gateway: handler}, token, log
}
func TestMantleWorkbenchResponses(t *testing.T) {
	const reasoning = `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"do-not-replay"}`
	const summary = `{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"brief"}]}`
	const message = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello"}]}`
	const refusal = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":"declined"}]}`
	const call = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"ping","arguments":"{}"}`
	const tools = `,"tools":[{"type":"function","name":"ping","parameters":{"type":"object"}}]`
	largeState := strings.Replace(reasoning, "do-not-replay", strings.Repeat("x", 70000), 1)
	const textDelta = `{"type":"response.output_text.delta","output_index":1,"item_id":"msg_1","delta":"hello"}`
	const summaryDelta = `{"type":"response.reasoning_summary_text.delta","output_index":0,"item_id":"rs_1","delta":"brief"}`
	const refusalDelta = `{"type":"response.refusal.delta","output_index":1,"item_id":"msg_1","delta":"declined"}`
	for _, tc := range []struct {
		name, output, status, extra, want string
		events                            []string
	}{
		{"plain", message, "completed", "", "hello", nil},
		{"empty summary", reasoning + "," + message, "completed", "", "hello", nil},
		{"summary", summary + "," + message, "completed", "", "brief", nil},
		{"tools", reasoning + "," + call, "completed", tools, "call_1", nil},
		{"refusal", reasoning + "," + refusal, "completed", "", "declined", nil},
		{"limit", reasoning + "," + message, "incomplete", "", "hello", nil},
		{"limit before text", reasoning, "incomplete", "", "", nil},
		{"stream", reasoning + "," + message, "completed", "", "hello", []string{textDelta}},
		{"stream summary", summary + "," + message, "completed", "", "brief", []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`,
			`{"type":"response.reasoning_summary_part.added","output_index":0,"summary_index":0}`,
			summaryDelta,
			`{"type":"response.reasoning_summary_text.done","output_index":0,"text":"brief"}`,
			`{"type":"response.reasoning_summary_part.done","output_index":0,"summary_index":0}`,
			`{"type":"response.output_item.done","output_index":0,"item":` + summary + `}`,
			textDelta}},
		{"stream terminal summary", summary + "," + message, "completed", "", "brief", []string{textDelta}},
		{"stream refusal", reasoning + "," + refusal, "completed", "", "declined", []string{refusalDelta, `{"type":"response.refusal.done","output_index":1,"refusal":"declined"}`}},
		{"large opaque state", largeState + "," + message, "completed", "", "hello", nil},
		{"stream large opaque state", largeState + "," + message, "completed", "", "hello", []string{textDelta}},
		{"stream snapshot only", reasoning + "," + message, "completed", "", "hello", []string{}},
		{"multiple summaries", summary + "," + strings.ReplaceAll(strings.ReplaceAll(summary, "rs_1", "rs_2"), "brief", "er") + "," + message, "completed", "", "briefer", nil},
		{"empty limit", "", "incomplete", "", "", nil},
		{"stream limit", reasoning, "incomplete", "", "", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := tc.events != nil
			calls := 0
			runtime, token, log := mantleWorkbench(t, recordingTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				var wire openaiapi.ResponseRequest
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					t.Fatal(err)
				}
				if r.URL.Path != "/openai/v1/responses" || wire.Model != "openai.gpt-5.6-sol" || wire.Stream != stream || wire.Store == nil || *wire.Store || len(wire.Include) > 0 {
					t.Fatal("wrong Mantle wire request")
				}
				body := fmt.Sprintf(`{"id":"resp_1","object":"response","created_at":7,"model":"openai.gpt-5.6-sol","status":%q,"output":[%s],"usage":{"input_tokens":2,"output_tokens":4,"output_tokens_details":{"reasoning_tokens":3},"total_tokens":6}}`, tc.status, tc.output)
				mime := "application/json"
				if stream {
					mime = "text/event-stream"
					var frames strings.Builder
					fmt.Fprint(&frames, "data: "+`{"type":"response.created","response":{"id":"resp_1","model":"openai.gpt-5.6-sol","created_at":7,"status":"in_progress"}}`+"\n\n")
					for _, e := range tc.events {
						fmt.Fprint(&frames, "data: "+e+"\n\n")
					}
					fmt.Fprintf(&frames, "data: "+`{"type":"response.%s","response":%s}`+"\n\n", tc.status, body)
					body = frames.String()
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}), domain.ProfileBedrockMantleOpenAIResponses)
			req := developerExecutionRequest(t, "responses", fmt.Sprintf(`{"model":"responses-sol","input":"hi","stream":%t%s}`, stream, tc.extra))
			req.Header.Set("Authorization", "Bearer "+token)
			if stream {
				req.Header.Set("Accept", "text/event-stream")
			}
			w := httptest.NewRecorder()
			runtime.executeAdminDeveloperRequest(w, req)
			b := w.Body.String()
			if w.Code != 200 || calls != 1 || !strings.Contains(b, tc.want) || !strings.Contains(b, `"status":"`+tc.status+`"`) || !strings.Contains(b, `"model":"responses-sol"`) || strings.Contains(b, "do-not-replay") || strings.Contains(b, "halro.responses.v1.") || !strings.Contains(b, `"reasoning_tokens":3`) {
				t.Fatalf("HTTP %d, calls %d: %.260s", w.Code, calls, b)
			}
			if strings.Contains(b, "encrypted_content") || strings.Contains(b, "event: error") {
				t.Fatal("unexpected state or stream error")
			}
			if strings.Contains(tc.output, "hello") && !strings.Contains(b, `"text":"hello"`) {
				t.Fatal("missing final message")
			}
			if strings.Contains(tc.output, "declined") && !strings.Contains(b, `"refusal":"declined"`) {
				t.Fatal("lost refusal type")
			}
			if strings.Contains(tc.output, "brief") && !strings.Contains(b, `"type":"summary_text","text":"`+tc.want+`"`) {
				t.Fatal("lost reasoning summary")
			}
			if stream && strings.Count(b, "event: response."+tc.status+"\n") != 1 {
				t.Fatal("unexpected terminal count")
			}
			if stream && tc.want == "brief" && strings.Count(b, "event: response.reasoning_summary_text.delta\n") != 1 {
				t.Fatal("summary duplicated or missing")
			}
			var settled []ledger.Event
			_, err := log.Replay(ledger.Watermark{}, func(r ledger.Record) error {
				if r.Event.Kind == ledger.EventAttemptSettled {
					settled = append(settled, r.Event)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(settled) != 1 || settled[0].ProviderInputTokens != 2 || settled[0].ProviderOutputTokens != 4 || settled[0].ProviderReasoningTokens != 3 || settled[0].CommittedMicrosUSD == nil || *settled[0].CommittedMicrosUSD != 10 || settled[0].Outcome != "success" {
				t.Fatal("expected one successful settlement at 2 input + 4×2 output, including 3 reasoning tokens")
			}
		})
	}
}

func TestMantleWorkbenchRejectsUnsupportedRequestsBeforeAWS(t *testing.T) {
	for _, tc := range []struct{ name, extra string }{
		{"stream tools", `,"stream":true,"tools":[{"type":"function","name":"ping","parameters":{"type":"object"}}]`},
		{"reasoning effort", `,"reasoning":{"effort":"high"}`},
		{"reasoning summary", `,"reasoning":{"summary":"auto"}`},
		{"stateful", `,"store":true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, token, _ := mantleWorkbench(t, recordingTransport(func(r *http.Request) (*http.Response, error) {
				t.Fatal("unsupported request reached upstream")
				return nil, nil
			}), domain.ProfileBedrockMantleOpenAIResponses)
			req := developerExecutionRequest(t, "responses", `{"model":"responses-sol","input":"hi"`+tc.extra+"}")
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			runtime.executeAdminDeveloperRequest(w, req)
			if w.Code < 400 || w.Code == 502 {
				t.Fatalf("status %d: %s", w.Code, w.Body)
			}
		})
	}
}

func TestMantleWorkbenchOtherRoutes(t *testing.T) {
	for _, tc := range []struct {
		profile domain.ProviderProfileID
		path    string
	}{
		{domain.ProfileBedrockMantleOpenAIChat, "/openai/v1/chat/completions"},
		{domain.ProfileBedrockMantleChat, "/v1/chat/completions"},
		{domain.ProfileBedrockMantleResponses, "/v1/responses"},
	} {
		t.Run(string(tc.profile), func(t *testing.T) {
			runtime, token, _ := mantleWorkbench(t, recordingTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != tc.path {
					t.Fatalf("wrong path %s", r.URL.Path)
				}
				var wire struct{ Model string }
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					t.Fatal(err)
				}
				body := fmt.Sprintf(`{"id":"chatcmpl_1","object":"chat.completion","created":7,"model":%q,"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok","reasoning_content":"brief"}}],"usage":{"prompt_tokens":2,"completion_tokens":4,"total_tokens":6}}`, wire.Model)
				if tc.profile == domain.ProfileBedrockMantleResponses {
					body = fmt.Sprintf(`{"id":"resp_1","object":"response","created_at":7,"model":%q,"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":2,"output_tokens":4,"total_tokens":6}}`, wire.Model)
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			}), tc.profile)
			req := developerExecutionRequest(t, "responses", `{"model":"responses-sol","input":"hi"}`)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			runtime.executeAdminDeveloperRequest(w, req)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"text":"ok"`) {
				t.Fatalf("status %d: %s", w.Code, w.Body)
			}
		})
	}
}
