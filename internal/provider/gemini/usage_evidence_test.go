package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	wire "github.com/akz142857/Halro/internal/compatibility/openai"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
	"github.com/akz142857/Halro/internal/semantic"
)

func TestPartialUsagePreservesEvidence(t *testing.T) {
	for _, tc := range []struct {
		raw                   string
		input, output, total  int64
		missingIn, missingOut bool
	}{
		{`{"totalTokenCount":15}`, 0, 0, 15, true, true},
		{`{"promptTokenCount":10,"totalTokenCount":15}`, 10, 5, 15, false, false},
		{`{"promptTokenCount":null,"candidatesTokenCount":5,"totalTokenCount":15}`, 10, 5, 15, false, false},
		{`{"promptTokenCount":0,"candidatesTokenCount":0,"totalTokenCount":0}`, 0, 0, 0, false, false},
		{`{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}`, 10, 5, 15, false, false},
		{`{"thoughtsTokenCount":7}`, 0, 7, 7, true, true},
	} {
		var native usageMetadata
		if err := json.Unmarshal([]byte(tc.raw), &native); err != nil {
			t.Fatal(err)
		}
		u := openAIUsage(native)
		got := wire.DecodeUsage(u)
		if got == nil || got.Validate() != nil || got.InputTokens != tc.input || got.OutputTokens != tc.output || got.TotalTokens != tc.total || got.InputIncomplete != tc.missingIn || got.OutputIncomplete != tc.missingOut {
			t.Errorf("%s: %+v", tc.raw, got)
		}
	}
}

func TestEmbeddingEstimateAndPartialFailure(t *testing.T) {
	for _, failAt := range []int{0, 1, 2} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == failAt {
				status := 429
				if failAt == 1 {
					status = 503
				}
				w.WriteHeader(status)
				w.Write([]byte(`{"error":{"message":"busy"}}`))
				return
			}
			w.Write([]byte(`{"embedding":{"values":[0.1,0.2]}}`))
		}))
		defer srv.Close()
		a := testAdapter(t, srv.URL)
		defer a.Close()
		res, err := a.Embed(context.Background(), provider.EmbeddingCall{RequestID: "req", ProviderModel: "gemini-embedding", Request: openaiapi.EmbeddingRequest{Input: json.RawMessage(`["hello","world"]`)}})
		var perr *provider.Error
		if errors.As(err, &perr) {
			t.Logf("calls=%d class=%q retryable=%t ambiguous=%t usage=%v", calls, perr.Class, perr.Retryable, perr.Ambiguous, res.Usage)
			if failAt == 0 || calls != failAt || !perr.Ambiguous || perr.Retryable || res.Usage == nil || !res.Usage.LocallyEstimated || res.Usage.PromptTokens != 3 {
				t.Error("partially executed call classified definitive")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		result, err := wire.DecodeEmbeddingResult(res)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("calls=%d source=%s input=%d", calls, result.Usage.Source, result.Usage.InputTokens)
		if failAt != 0 || result.Usage.Source != "locally_estimated" || result.Usage.InputTokens != 5 {
			t.Error("local estimate misclassified")
		}
	}
}

func TestGeminiTerminalUsageDoesNotEraseMissingCounters(t *testing.T) {
	for _, tc := range []struct {
		tail    string
		output  int64
		missing bool
	}{
		{`{"promptTokenCount":3}`, 0, true},
		{`{"candidatesTokenCount":2}`, 2, false},
		{`{"totalTokenCount":5}`, 2, false},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + `{"candidates":[{"content":{"parts":[{"text":"hel"}]},"index":0}],"usageMetadata":{"promptTokenCount":3}}` + "\n\n"))
			_, _ = w.Write([]byte("data: " + `{"candidates":[{"content":{"parts":[{"text":"lo"}]},"index":0,"finishReason":"STOP"}],"usageMetadata":` + tc.tail + "}\n\n"))
		}))
		defer server.Close()
		a := testAdapter(t, server.URL)
		defer a.Close()
		got, err := a.ChatStream(t.Context(), provider.ChatCall{RequestID: "req", ProviderModel: "gemini-test", Request: openaiapi.ChatCompletionRequest{Messages: []openaiapi.Message{{Role: "user", Content: openaiapi.TextContent("hi")}}}}, func(semantic.Event) error { return nil })
		if err != nil || got == nil || got.PromptTokens != 3 || got.InputIncomplete || got.CompletionTokens != tc.output || got.OutputIncomplete != tc.missing {
			t.Fatalf("tail=%s usage=%+v err=%v", tc.tail, got, err)
		}
	}
}
