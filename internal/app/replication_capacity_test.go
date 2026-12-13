package app

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/provider"
)

// Exercise the complete HTTP and settlement path. Only the upstream model
// is a fixture. Keep the load out of ordinary correctness and race suites.
func TestReplicationGatewayCapacity(t *testing.T) {
	workers, count := 8, 32
	switch os.Getenv("HALRO_RUN_HA_CAPACITY") {
	case "1":
	case "64":
		workers, count = 64, 256
	case "long":
		workers, count = 64, 8192
	default:
		t.Skip("set HALRO_RUN_HA_CAPACITY to 1, 64 or long")
	}
	shape := func(cfg *config.Config) {
		// A single loopback address generates the entire workload. Only
		// the long profile exceeds the default source admission budget.
		if count > cfg.Gateway.SourceRateLimit.SourceRequestsPerMinute() {
			rpm := count
			cfg.Gateway.SourceRateLimit.RequestsPerMinute = &rpm
		}
	}
	var standaloneRPS float64
	var standaloneP99 time.Duration
	for _, mode := range []string{"standalone", "three", "one-replica-offline"} {
		t.Run(mode, func(t *testing.T) {
			var rt *Runtime
			var boot BootstrapResult
			var peers []*Runtime
			if mode == "standalone" {
				rt, boot, _ = openBootstrappedRuntimeShaped(t, "gpt-test", shape)
			} else {
				pair, third := openReplicationGroupShaped(t, true, shape)
				rt, boot = pair.primary, pair.bootstrap
				serveReplicationMember(t, rt, pair.listenerPrimary)
				serveReplicationMember(t, pair.replica, pair.listenerReplica)
				stopThird := serveReplicationMember(t, third, nil)
				waitForReplicationCondition(t, "initial quorum", rt.replication.startupReady.Load)
				peers = []*Runtime{pair.replica, third}
				if mode == "one-replica-offline" {
					stopThird()
					waitForReplicationCondition(t, "third disconnected", func() bool { return !rt.replication.manager.PeerConnections()["halro-2"] })
					peers = peers[:1]
				}
			}
			if workers == 64 {
				project, err := rt.store.GetProject(t.Context(), boot.ProjectID)
				if err != nil {
					t.Fatal(err)
				}
				project.RPM, project.TPM, project.MaxConcurrency = max(300, int64(count)), 2_000_000, int64(workers)
				if _, err := rt.store.PutProject(t.Context(), project, project.Revision, nil); err != nil {
					t.Fatal(err)
				}
				if err := rt.auth.Refresh(t.Context(), rt.store); err != nil {
					t.Fatal(err)
				}
			}
			target, ok := rt.providers.Resolve("chat")
			if !ok {
				t.Fatal("missing chat route")
			}
			var calls atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					io.WriteString(w, `{"id":"gpt-test","object":"model"}`)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
					http.Error(w, "unexpected route", 404)
					return
				}
				calls.Add(1)
				opsiqueCompletion(w, "gpt-test")
			}))
			defer upstream.Close()
			registry := provider.NewRegistry()
			registerOpsiqueUpstream(t, rt, registry, target, upstream, &opsiqueAttemptTimings{requests: make(map[string][]opsiqueAttemptSample)})
			rt.providers.Replace(registry)
			server := httptest.NewServer(rt.gatewayHandler())
			defer server.Close()
			client := server.Client()
			client.Timeout = 30 * time.Second
			requests := make([]*http.Request, count)
			elapsed := make([]time.Duration, count)
			for i := range requests {
				requests[i] = opsiqueRequest(t, server.URL, boot.GatewayKey, fmt.Sprintf("ha-%d", i), `{"model":"chat","messages":[{"role":"user","content":"hello"}],"max_tokens":64}`)
			}
			var group sync.WaitGroup
			var startIndex uint64
			if rt.replication != nil {
				startIndex = rt.replication.publisher.Snapshot().DurableIndex
			}
			startStats := rt.ledger.Stats()
			startMetadata := rt.store.MetadataWriteStats()
			start := time.Now()
			for worker := range workers {
				group.Go(func() {
					for i := worker; i < count; i += workers {
						before := time.Now()
						resp, err := client.Do(requests[i])
						if err != nil {
							t.Error(err)
							return
						}
						body, err := io.ReadAll(resp.Body)
						resp.Body.Close()
						elapsed[i] = time.Since(before)
						if err != nil || resp.StatusCode != 200 || !bytes.Contains(body, []byte(opsiqueFixtureReply)) {
							t.Errorf("request %d status=%d err=%v body=%.300s", i, resp.StatusCode, err, body)
							return
						}
					}
				})
			}
			group.Wait()
			total := time.Since(start)
			stats := rt.ledger.Stats()
			metadata := rt.store.MetadataWriteStats()
			t.Logf("WAL records=%d batches=%d sync=%s metadata callbacks=%d transactions=%d",
				stats.Records-startStats.Records, stats.Batches-startStats.Batches, stats.SyncDuration-startStats.SyncDuration,
				metadata.BatchCalls-startMetadata.BatchCalls, metadata.BatchTransactions-startMetadata.BatchTransactions)
			var lastIndex uint64
			if rt.replication != nil {
				head := rt.replication.publisher.Snapshot()
				lastIndex = head.DurableIndex
				t.Logf("ordered frames=%d unconfirmed=%d transitions=%v", head.DurableIndex-startIndex, head.DurableIndex-head.ConfirmedIndex, rt.replication.coordinator.AvailabilityTransitions().Events)
			}
			if calls.Load() != int64(count) {
				t.Fatalf("upstream calls=%d want=%d", calls.Load(), count)
			}
			assertOpsiqueSettled(t, rt, count, count, func(ledger.Event) {})
			if rt.replication != nil {
				waitForReplicationCondition(t, "Primary confirmed through workload", func() bool {
					return rt.replication.publisher.Snapshot().ConfirmedIndex >= lastIndex
				})
			}
			for _, peer := range peers {
				waitForReplicationCondition(t, "Replica applied through workload", func() bool {
					return peer.replication.publisher.Snapshot().AppliedIndex >= lastIndex
				})
			}
			slices.Sort(elapsed)
			rps, p99 := float64(count)/total.Seconds(), elapsed[(count*99+99)/100-1]
			t.Logf("requests=%d workers=%d rps=%.2f p50=%v p95=%v p99=%v", count, workers, rps, elapsed[count/2-1], elapsed[(count*95+99)/100-1], p99)
			if mode == "standalone" {
				standaloneRPS, standaloneP99 = rps, p99
			} else if standaloneRPS > 0 {
				t.Logf("relative to standalone: throughput=%.1f%% p99 delta=%v", 100*rps/standaloneRPS, p99-standaloneP99)
			}
		})
	}
}
