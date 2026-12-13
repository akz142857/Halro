package app

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/provider"
)

// A whole wave can discover that it is over budget after taking its price
// pins. Each refusal must finish without dispatching or retaining a key.
func TestBudgetRefusalHTTP(t *testing.T) {
	t.Run("all", func(t *testing.T) { testBudgetWave(t, false) })
	t.Run("mixed", func(t *testing.T) { testBudgetWave(t, true) })
}

func testBudgetWave(t *testing.T, mixed bool) {
	budget := int64(1)
	if mixed {
		budget = 10_000
	}
	ctx := t.Context()
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	boot, err := Bootstrap(ctx, cfg, BootstrapOptions{
		ProviderName: "Local", ProviderType: domain.ProviderOpenAI, ProviderBaseURL: "https://api.openai.com", ProviderModel: "gpt-test", PublicModel: "chat", ProjectName: "Refusal",
		DailyBudgetMicrosUSD: budget, InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 2_000_000,
	}, []byte("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := Open(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	target, found := rt.providers.Resolve("chat")
	if !found {
		t.Fatal("missing route")
	}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); opsiqueCompletion(w, "gpt-test") }))
	defer upstream.Close()
	registry := provider.NewRegistry()
	registerOpsiqueUpstream(t, rt, registry, target, upstream, &opsiqueAttemptTimings{requests: make(map[string][]opsiqueAttemptSample)})
	rt.providers.Replace(registry)
	server := httptest.NewServer(rt.gatewayHandler())
	defer server.Close()
	client := server.Client()
	client.Timeout = 30 * time.Second
	n := 8
	if os.Getenv("HALRO_RUN_REFUSAL_CAPACITY") == "1" {
		n = 60
	}
	before, err := rt.store.MetadataJournalState()
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type result struct {
		success bool
		elapsed time.Duration
	}
	done := make(chan result, n)
	wantCalls := 0
	for i := range n {
		success := mixed && i%2 == 0
		tokens := 512
		if mixed {
			// Even all small reservations together fit the budget. A single
			// large reservation exceeds the entire daily allowance.
			tokens = 16_384
			if success {
				tokens = 32
				wantCalls++
			}
		}
		req := opsiqueRequest(t, server.URL, boot.GatewayKey, "refusal-"+strconv.Itoa(i), fmt.Sprintf(`{"model":"chat","messages":[{"role":"user","content":"hello"}],"max_tokens":%d}`, tokens))
		go func() {
			<-start
			begin := time.Now()
			defer func() { done <- result{success, time.Since(begin)} }()
			resp, err := client.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			valid := resp.StatusCode == http.StatusForbidden && bytes.Contains(body, []byte("budget_exceeded"))
			if success {
				valid = resp.StatusCode == http.StatusOK && bytes.Contains(body, []byte(opsiqueFixtureReply))
			}
			if err != nil || !valid {
				t.Errorf("status=%d body=%s err=%v", resp.StatusCode, body, err)
			}
		}()
	}
	close(start)
	var ok, refused []time.Duration
	for range n {
		r := <-done
		if r.success {
			ok = append(ok, r.elapsed)
		} else {
			refused = append(refused, r.elapsed)
		}
	}
	after, err := rt.store.MetadataJournalState()
	if err != nil {
		t.Fatal(err)
	}
	report := func(group string, times []time.Duration) {
		if len(times) == 0 {
			return
		}
		slices.Sort(times)
		count := len(times)
		t.Logf("%s requests=%d p50=%v p95=%v journal_frames=%d", group, count, times[(count-1)/2], times[(95*count-1)/100], after.Sequence-before.Sequence)
	}
	report("ok", ok)
	report("refused", refused)
	if int(calls.Load()) != wantCalls {
		t.Fatalf("provider calls=%d, want %d", calls.Load(), wantCalls)
	}
	rows, err := rt.store.ListProviderResources(ctx)
	if err != nil || len(rows) != wantCalls {
		t.Fatalf("claims=%d err=%v", len(rows), err)
	}
	for _, r := range rows {
		if r.CreationStatus != "completed" {
			t.Fatalf("unfinished claim: %s", r.CreationStatus)
		}
	}
	refs := rt.store.BeginPriceReferenceCheck()
	counts := make(map[ledger.EventKind]int)
	_, err = rt.ledger.Replay(ledger.Watermark{}, func(record ledger.Record) error {
		counts[record.Event.Kind]++
		return refs.Observe(record)
	})
	if err != nil {
		t.Fatal(err)
	}
	for event, want := range map[ledger.EventKind]int{
		ledger.EventRequestAccepted: n, ledger.EventRequestFinalized: n,
		ledger.EventAttemptStarted: wantCalls, ledger.EventReservationCreated: wantCalls, ledger.EventAttemptSettled: wantCalls,
	} {
		if counts[event] != want {
			t.Errorf("event %v: got %d, want %d", event, counts[event], want)
		}
	}
	if err := refs.Finish(); err != nil {
		t.Fatal(err)
	}
}
