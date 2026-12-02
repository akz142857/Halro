package gateway

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/redaction"
	"github.com/akz142857/Halro/internal/routegate"
)

// Candidate resolution drops ineligible targets before the operation filter, so
// an alias whose every deployment is refused used to fall into the "operation
// unsupported" branch and answer 400 — blaming the request for an upstream
// state. It is the same condition a suspension reports, and it gets the same
// shape now.
func TestChatReportsUnhealthyUpstreamAsUnavailableNotUnsupported(t *testing.T) {
	f := newFixture(t, 1_000)
	defer f.close()
	now := time.Now()
	f.gate.ObserveProbe("dep_target_1", routegate.DeploymentProbe{Healthy: false, ObservedAt: now}, now)

	_, err := f.service.Chat(context.Background(), f.plaintext, chatRequest())
	var gatewayErr *Error
	// The refusal is typed now: an operator reading "temporarily out of service"
	// looks for an outage, and that is the right place to look for this one.
	if !errors.As(err, &gatewayErr) || gatewayErr.Code != "all_candidates_suspended" ||
		gatewayErr.HTTPStatus != 503 || gatewayErr.RetryAfter <= 0 {
		t.Fatalf("unexpected error: %#v", err)
	}
	if f.adapter.calls != 0 {
		t.Fatalf("provider was called %d times", f.adapter.calls)
	}

	// A genuinely unsupported operation on the same unhealthy alias still says
	// so: health must not upgrade a capability refusal into a retryable 503.
	if supported := f.registry.SupportsOperation("chat", provider.OperationRerank, ""); supported {
		t.Fatal("fixture target unexpectedly claims rerank")
	}

	// Recovery is symmetric: a healthy probe restores ordinary resolution.
	f.gate.ObserveProbe("dep_target_1", routegate.DeploymentProbe{Healthy: true, ObservedAt: now}, now)
	if _, err := f.service.Chat(context.Background(), f.plaintext, chatRequest()); err != nil {
		t.Fatalf("healthy target refused: %v", err)
	}
}

func TestSupportsOperationIgnoresEligibility(t *testing.T) {
	registry := provider.NewRegistry()
	adapter := &fakeAdapter{}
	if err := registry.Register(provider.Target{
		ID: "target_h", DeploymentID: "dep_h", PublicModel: "alias", ProviderModel: "m",
		Adapter: adapter, Capabilities: provider.Capabilities{Chat: true, Streaming: true},
	}); err != nil {
		t.Fatal(err)
	}
	gate := routegate.New(routegate.Config{AvailabilityThreshold: 1})
	registry.SetEligibility(gate)
	probeAt := time.Now()
	gate.ObserveProbe("dep_h", routegate.DeploymentProbe{Healthy: false, ObservedAt: probeAt}, probeAt)
	if candidates := registry.ResolveCandidatesFor("alias", provider.OperationChat); len(candidates) != 0 {
		t.Fatalf("unhealthy target still resolved: %#v", candidates)
	}
	if !registry.SupportsOperation("alias", provider.OperationChat, "") {
		t.Fatal("supported operation was hidden by a suspension")
	}
	if registry.SupportsOperation("alias", provider.OperationEmbeddings, "") {
		t.Fatal("unsupported operation was reported as supported")
	}
	if registry.SupportsOperation("absent", provider.OperationChat, "") {
		t.Fatal("unknown alias was reported as supported")
	}
}

// Regression for 261202-F-07: local outbound redaction rejection, downstream
// client SSE write failures (e.g. write deadline/disconnect), and per-project
// MaxStreamDuration expiration are not upstream provider outages and must never
// trip RouteGate suspensions for shared deployments/providers.
func TestStreamDownstreamRedactionAndProjectTimeoutDoNotSuspendRouteGate(t *testing.T) {
	f := newFixture(t, 100_000)
	defer f.close()

	// Configure an aggressive RouteGate (threshold=2) so any misattributed
	// local failure trips suspension immediately within a handful of calls.
	gate := routegate.New(routegate.Config{AvailabilityThreshold: 2})
	f.registry.SetEligibility(gate)
	f.service.routes = gate

	// 1. Outbound streaming redaction rejection (Action: "reject") repeated 5x.
	redactor, err := redaction.New([]domain.RedactionPolicy{{
		ID:      "pol_reject_out",
		Name:    "reject-secret-token",
		Enabled: true,
		Mode:    "bounded_stream",
		Rules: []domain.RedactionRule{{
			ID:      "rule_secret_marker",
			Name:    "secret_marker",
			Kind:    "regex",
			Pattern: `FORBIDDEN_TOKEN_[0-9]{3}`,
			Scopes:  []string{"outbound"},
			Action:  "reject",
			Enabled: true,
		}},
	}})
	if err != nil {
		t.Fatalf("new redactor: %v", err)
	}
	f.service.redactor = redactor

	proj := f.project
	proj.RedactionPolicyID = "pol_reject_out"
	if err := f.service.auth.Refresh(context.Background(), source{
		keys: []domain.GatewayKey{f.key}, projects: []domain.Project{proj},
	}); err != nil {
		t.Fatalf("refresh auth: %v", err)
	}

	f.adapter.streamChunks = []openaiapi.ChatCompletionResponse{{
		ID: "chunk_1", Object: "chat.completion.chunk", Model: "provider-model",
		Choices: []openaiapi.Choice{{
			Index: 0, Delta: &openaiapi.Message{Role: "assistant", Content: openaiapi.TextContent("leak FORBIDDEN_TOKEN_999")},
		}},
	}}
	streamReq := chatRequest()
	streamReq.Stream = true

	for i := 0; i < 5; i++ {
		err := f.service.ChatStream(context.Background(), f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error {
			return nil
		})
		var gwErr *Error
		if !errors.As(err, &gwErr) || gwErr.Code != "sensitive_output_detected" {
			t.Fatalf("iter %d: expected sensitive_output_detected, got %v", i, err)
		}
	}
	if snap := gate.Snapshot(time.Now()); len(snap) != 0 {
		t.Fatalf("outbound redaction rejections suspended RouteGate: %#v", snap)
	}

	// Clear redaction policy for cases 2 & 3.
	proj.RedactionPolicyID = ""
	if err := f.service.auth.Refresh(context.Background(), source{
		keys: []domain.GatewayKey{f.key}, projects: []domain.Project{proj},
	}); err != nil {
		t.Fatalf("refresh auth: %v", err)
	}
	f.adapter.streamChunks = []openaiapi.ChatCompletionResponse{{
		ID: "chunk_ok", Object: "chat.completion.chunk", Model: "provider-model",
		Choices: []openaiapi.Choice{{
			Index: 0, Delta: &openaiapi.Message{Role: "assistant", Content: openaiapi.TextContent("hello")},
		}},
	}}

	// 2. Downstream SSE emit failures (e.g. client socket write deadline exceeded) repeated 5x.
	for i := 0; i < 5; i++ {
		err := f.service.ChatStream(context.Background(), f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error {
			return os.ErrDeadlineExceeded
		})
		if err == nil {
			t.Fatalf("iter %d: expected downstream emit error", i)
		}
	}
	if snap := gate.Snapshot(time.Now()); len(snap) != 0 {
		t.Fatalf("downstream write errors suspended RouteGate: %#v", snap)
	}

	// 3. Per-project MaxStreamDuration timeout repeated 5x while upstream is streaming.
	proj.MaxStreamDuration = 25 * time.Millisecond
	if err := f.service.auth.Refresh(context.Background(), source{
		keys: []domain.GatewayKey{f.key}, projects: []domain.Project{proj},
	}); err != nil {
		t.Fatalf("refresh auth: %v", err)
	}
	f.adapter.holdStream = true
	for i := 0; i < 5; i++ {
		err := f.service.ChatStream(context.Background(), f.plaintext, streamReq, func(openaiapi.ChatCompletionResponse) error {
			return nil
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("iter %d: expected DeadlineExceeded on MaxStreamDuration, got %v", i, err)
		}
	}
	if snap := gate.Snapshot(time.Now()); len(snap) != 0 {
		t.Fatalf("project MaxStreamDuration timeouts suspended RouteGate: %#v", snap)
	}

	// Confirm the healthy target continues to serve immediately without suspension.
	f.adapter.holdStream = false
	proj.MaxStreamDuration = 0
	if err := f.service.auth.Refresh(context.Background(), source{
		keys: []domain.GatewayKey{f.key}, projects: []domain.Project{proj},
	}); err != nil {
		t.Fatalf("refresh auth: %v", err)
	}
	if _, err := f.service.Chat(context.Background(), f.plaintext, chatRequest()); err != nil {
		t.Fatalf("healthy target refused after local failures: %v", err)
	}
}
