package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/openaiapi"
	"github.com/akz142857/Halro/internal/provider"
)

// Keep one real worker occupied on loopback so admission always sees a
// nonempty queue. Include ingress, authentication, input sealing and durable
// metadata writes in each measurement, then verify all the answers.
func TestDeferredHTTPAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	rt, bootstrap, _ := openBootstrappedRuntimeShaped(t, "gpt-test", func(c *config.Config) { c.Gateway.DeferredResponseWorkers = 1 })
	history, samples := 0, 2
	if os.Getenv("HALRO_RUN_DEFERRED_CAPACITY") == "1" {
		history, samples = 10_000, 30
	}
	project, err := rt.store.GetProject(ctx, bootstrap.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	project.DeferredResponses, project.MaxDeferredQueue = true, int64(samples+1)
	project.RPM, project.TPM = 300, 2_000_000
	if _, err := rt.store.PutProject(ctx, project, project.Revision, nil); err != nil {
		t.Fatal(err)
	}
	if err := rt.auth.Refresh(ctx, rt.store); err != nil {
		t.Fatal(err)
	}
	target, ok := rt.providers.Resolve("chat")
	if !ok {
		t.Fatal("missing route")
	}
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-release:
			opsiqueCompletion(w, "gpt-test")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	defer unblock()
	registry := provider.NewRegistry()
	registerOpsiqueUpstream(t, rt, registry, target, upstream, &opsiqueAttemptTimings{requests: make(map[string][]opsiqueAttemptSample)})
	rt.providers.Replace(registry)
	if history > 0 {
		seedDeferredHistory(t, ctx, rt, project.ID, target, history)
	}
	server := httptest.NewServer(rt.gatewayHandler())
	defer server.Close()
	request := func(method, path, key string, want int) openaiapi.Response {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"model":"chat","input":"hello","background":true}`)
		}
		req, err := http.NewRequestWithContext(ctx, method, server.URL+"/v1/responses"+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bootstrap.GatewayKey)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("status=%d err=%v body=%s", resp.StatusCode, err, raw)
		}
		var result openaiapi.Response
		if want == 429 {
			if resp.Header.Get("Retry-After") == "" {
				t.Fatal("missing retry hint")
			}
		} else if err := json.Unmarshal(raw, &result); err != nil || result.ID == "" {
			t.Fatalf("invalid response: %s", raw)
		}
		return result
	}
	first := request(http.MethodPost, "", "warm", 200)
	for calls.Load() == 0 {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	ids := []string{first.ID}
	var times []time.Duration
	for i := range samples {
		start := time.Now()
		result := request(http.MethodPost, "", fmt.Sprintf("task-%d", i), 200)
		times = append(times, time.Since(start))
		if result.Status != domain.DeferredQueued || slices.Contains(ids, result.ID) {
			t.Fatalf("invalid task %s %s", result.ID, result.Status)
		}
		ids = append(ids, result.ID)
	}
	slices.Sort(times)
	t.Logf("history=%d samples=%d POST p50=%s p95=%s", history, samples, times[(samples-1)/2], times[(95*samples-1)/100])
	request(http.MethodPost, "", "overflow", 429)
	if retry := request(http.MethodPost, "", "warm", 200); retry.ID != first.ID {
		t.Fatal("duplicate changed id at capacity")
	}
	unblock()
	for {
		n, err := rt.store.CountPendingDeferredResponses(ctx, project.ID)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, id := range ids {
		answer := request(http.MethodGet, "/"+id, "", 200)
		if answer.ID != id || answer.Status != domain.DeferredCompleted {
			t.Fatalf("retrieval %s: status=%s error=%v", id, answer.Status, answer.Error)
		}
	}
	if calls.Load() != int64(len(ids)) {
		t.Fatalf("calls=%d tasks=%d", calls.Load(), len(ids))
	}
}

func seedDeferredHistory(t *testing.T, ctx context.Context, rt *Runtime, project string, target provider.Target, n int) {
	t.Helper()
	const writers = 128
	results := make(chan error, writers)
	now := time.Now().UTC()
	for i := range writers {
		go func() {
			for j := i; j < n; j += writers {
				id := fmt.Sprintf("idm_%05d", j)
				_, err := rt.store.PutProviderResource(ctx, domain.ProviderResource{
					ID: id, Kind: domain.ResourceInferenceCall, ProjectID: project,
					ProviderID: target.ProviderID, DeploymentID: target.DeploymentID, ProfileID: target.ProfileID, PublicModel: "chat",
					IdempotencyKeyHash: sha256.Sum256([]byte(id)), RequestFingerprint: sha256.Sum256([]byte("body")),
					CreationStatus: "completed", Status: "completed", CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour),
				}, 0)
				if err != nil {
					results <- err
					return
				}
			}
			results <- nil
		}()
	}
	for range writers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}
