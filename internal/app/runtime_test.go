package app

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/bearercred"
	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/replication"
	"github.com/akz142857/Halro/internal/store/lock"
)

func TestGatewayRootIdentifiesHAClusterAndRoleForNonBillableServiceProbe(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	readRoot := func() map[string]any {
		response := httptest.NewRecorder()
		runtime.gatewayRouter().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("root status=%d body=%s", response.Code, response.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	if body := readRoot(); body["role"] != nil || body["cluster_id"] != nil {
		t.Fatalf("Standalone unexpectedly exposed HA identity: %#v", body)
	}
	publisher, err := replication.NewStatePublisher(filepath.Join(t.TempDir(), "state.json"), make([]byte, 32), replication.MemberState{
		Version: replication.StateVersion, ClusterID: "test-cluster", Incarnation: "inc_1", NodeID: "halro-0",
		Role: replication.RolePrimary, Term: 1, PromisedTerm: 1,
		Peers: []replication.StatePeer{{Name: "halro-1", Address: "private.invalid:9910", SPKISHA256: "sha256:" + strings.Repeat("a", 64)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer publisher.Close()
	runtime.replication = &replicationRuntime{role: replication.RolePrimary, publisher: publisher}
	defer func() { runtime.replication = nil }()
	runtime.replication.startupReady.Store(true)
	if body := readRoot(); body["role"] != "primary" || body["cluster_id"] != "test-cluster" {
		t.Fatalf("HA root identity=%#v", body)
	}
	replicaPublisher, err := replication.NewStatePublisher(filepath.Join(t.TempDir(), "state.json"), make([]byte, 32), replication.MemberState{
		Version: replication.StateVersion, ClusterID: "test-cluster", Incarnation: "inc_1", NodeID: "halro-1",
		Role: replication.RoleReplica, Term: 1, PromisedTerm: 1,
		Peers: []replication.StatePeer{{Name: "halro-0", Address: "private.invalid:9910", SPKISHA256: "sha256:" + strings.Repeat("a", 64)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer replicaPublisher.Close()
	runtime.replication = &replicationRuntime{role: replication.RoleReplica, publisher: replicaPublisher}
	runtime.replication.startupReady.Store(true)
	if body := readRoot(); body["role"] != "replica" || body["cluster_id"] != "test-cluster" {
		t.Fatalf("HA Replica root identity=%#v", body)
	}
}

func TestInitializeOpenAndReadiness(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()

	request := httptest.NewRequest(http.MethodGet, "/health/ready", nil)
	response := httptest.NewRecorder()
	runtime.gatewayRouter().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unexpected readiness status: %d %s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["accounting"] != "healthy" {
		t.Fatalf("unexpected readiness body: %#v", body)
	}

	runtime.status.MarkUnavailable()
	response = httptest.NewRecorder()
	runtime.gatewayRouter().ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable accounting must fail readiness, got %d", response.Code)
	}
}

func TestRuntimeHoldsExclusiveDataLock(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	first, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	if _, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err != lock.ErrAlreadyLocked {
		t.Fatalf("expected exclusive lock error, got %v", err)
	}
}

func TestLedgerStateIsRebuiltDuringOpen(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	event := ledger.Event{
		EventID:               "evt_reservation",
		Kind:                  ledger.EventReservationCreated,
		RequestID:             "req_1",
		AttemptID:             "req_1:1",
		ProjectID:             "prj_1",
		PeriodID:              "prj_1:2026-07-31:tz1",
		OccurredAt:            time.Now().UTC(),
		ReservationMicrosUSD:  ledger.MicrosUSD(500),
		PeriodTimezone:        "UTC",
		PeriodTimezoneVersion: 1,
	}
	if _, err := runtime.ledger.Append(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}

	runtime, err = Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	if got := runtime.state.Balance(event.ProjectID, event.PeriodID, event.PeriodTimezoneVersion).ReservedMicrosUSD; got != 0 || runtime.state.PendingReservations() != 0 {
		t.Fatalf("pending pre-I/O reservation was not recovered: reserved=%d pending=%d", got, runtime.state.PendingReservations())
	}
	if len(runtime.state.UnfinishedRequests()) != 0 {
		t.Fatal("legacy request left open after recovery")
	}
	var settlements, finals int
	if _, err := runtime.ledger.Replay(ledger.Watermark{}, func(r ledger.Record) error {
		e := r.Event
		if e.RequestID != event.RequestID {
			return nil
		}
		if e.PeriodStartMicros != 0 || e.PeriodEndMicros != 0 {
			t.Errorf("legacy period bounds changed: %d to %d", e.PeriodStartMicros, e.PeriodEndMicros)
		}
		if e.Kind == ledger.EventAttemptSettled {
			settlements++
			if e.CommittedMicrosUSD == nil || *e.CommittedMicrosUSD != 0 {
				t.Error("unstarted reservation charged")
			}
		}
		if e.Kind == ledger.EventRequestFinalized {
			finals++
		}
		return nil
	}); err != nil || settlements != 1 || finals != 1 {
		t.Fatalf("settlements=%d finals=%d err=%v", settlements, finals, err)
	}
}

func TestOpenRejectsWrongMasterKey(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	replacement := make([]byte, 32)
	if _, err := rand.Read(replacement); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Storage.MasterKey.File, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	clear(replacement)
	if _, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Fatal("wrong master key must fail during open")
	}
}

func TestRuntimeWritesVerifiableStartupAndShutdownAuditEvents(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	summary, err := VerifyAudit(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Startup, the signed-catalog update policy, and shutdown are all security-
	// relevant state transitions and must remain in the verifiable audit chain.
	if summary.Records != 3 {
		t.Fatalf("audit records=%d want=3", summary.Records)
	}
}

func TestRuntimeLogsTheBoundariesOfClosingDurableState(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	// Without these, a log that simply stops after "listener started" reads the
	// same whether the process drained or was killed. Serve logs the listener
	// drain; this pair brackets closing the durable state after it.
	for _, expected := range []string{"closing runtime", "runtime closed"} {
		if !strings.Contains(logs.String(), expected) {
			t.Fatalf("shutdown log %q does not contain %q", logs.String(), expected)
		}
	}
}

func TestMetricsRequireDerivedBearerToken(t *testing.T) {
	cfg := testConfig(t)
	cfg.Metrics.Enabled = true
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	response := httptest.NewRecorder()
	runtime.metricsRouter().ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized metrics status=%d", response.Code)
	}
	token, err := MetricsToken(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(token)
	request = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	request.Header.Set("Authorization", "Bearer "+string(token))
	response = httptest.NewRecorder()
	runtime.metricsRouter().ServeHTTP(response, request)
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), "halro_requests_total") ||
		!strings.Contains(response.Body.String(), "halro_process_goroutines") ||
		!strings.Contains(response.Body.String(), "halro_policy_rejections_total") ||
		!strings.Contains(response.Body.String(), "halro_provider_active_requests") ||
		strings.Contains(response.Body.String(), string(token)) {
		t.Fatalf("metrics response status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestVersionedMetricsCredentialsRotateAndRevokeWithoutRestart(t *testing.T) {
	cfg := testConfig(t)
	cfg.Metrics.Enabled = true
	cfg.Metrics.CredentialFile = filepath.Join(filepath.Dir(cfg.Storage.MasterKey.File), "metrics-credentials.json")
	now := time.Now().UTC()
	first, err := bearercred.Rotate(cfg.Metrics.CredentialFile, time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(first.Token)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()

	assertMetricsStatus := func(token []byte, want int) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		request.Header.Set("Authorization", "Bearer "+string(token))
		response := httptest.NewRecorder()
		runtime.metricsRouter().ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("metrics status=%d want=%d body=%s", response.Code, want, response.Body.String())
		}
	}
	assertMetricsStatus(first.Token, http.StatusOK)
	second, err := bearercred.Rotate(cfg.Metrics.CredentialFile, time.Minute, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer clear(second.Token)
	assertMetricsStatus(first.Token, http.StatusOK)
	assertMetricsStatus(second.Token, http.StatusOK)
	if err := bearercred.Revoke(cfg.Metrics.CredentialFile, first.Version, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	assertMetricsStatus(first.Token, http.StatusUnauthorized)
	assertMetricsStatus(second.Token, http.StatusOK)
}

func TestMetricsContractHasTypesHistogramsAndNoForbiddenLabels(t *testing.T) {
	cfg := testConfig(t)
	cfg.Metrics.Enabled = true
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	token, err := MetricsToken(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(token)
	request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	request.Header.Set("Authorization", "Bearer "+string(token))
	response := httptest.NewRecorder()
	runtime.metricsRouter().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("metrics status=%d body=%s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	assertMetricsExpositionContract(t, body)
	for _, required := range []string{
		"# TYPE halro_request_latency_seconds histogram",
		"halro_request_latency_seconds_bucket{le=\"+Inf\"}",
		"# TYPE halro_attempt_latency_seconds histogram",
		"# TYPE halro_build_info gauge",
		"# TYPE go_goroutines gauge",
		"# TYPE process_start_time_seconds gauge",
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("metrics contract missing %q", required)
		}
	}
	for _, forbidden := range []string{"project_id=", "key_id=", "route_id=", "request_id=", "source_ip=", "model="} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("metrics contract contains forbidden label %q", forbidden)
		}
	}
}

func TestMetricsScrapeConcurrencyIsBounded(t *testing.T) {
	cfg := testConfig(t)
	cfg.Metrics.Enabled = true
	cfg.Metrics.MaxConcurrentScrapes = 1
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	token, err := MetricsToken(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(token)
	runtime.metricsScrapes <- struct{}{}
	defer func() { <-runtime.metricsScrapes }()
	request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	request.Header.Set("Authorization", "Bearer "+string(token))
	response := httptest.NewRecorder()
	runtime.metricsRouter().ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || runtime.metricsBusy.Load() != 1 {
		t.Fatalf("busy metrics response=%d rejected=%d", response.Code, runtime.metricsBusy.Load())
	}
}

func TestAuditCheckpointDetectsDeletedSuffix(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	startupBytes := runtime.audit.Summary().Bytes
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(cfg.AuditPath(), startupBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyAudit(context.Background(), cfg); err == nil {
		t.Fatal("deleted audit suffix must conflict with the bbolt checkpoint")
	}
}

func TestUsageAggregateMatchesReplayAfterRestart(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	request, err := runtime.accounting.BeginRequestDetailed(
		context.Background(), "project_1", "key_1", "request_1", "chat",
	)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := runtime.accounting.ReserveAttemptDetailed(
		context.Background(), request, 0, 10,
		budget.AttemptMetadata{
			RouteID: "route_1", ProviderID: "provider_1", ProviderModel: "model_1",
			AttemptNumber: 1,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.accounting.MarkStarted(context.Background(), attempt); err != nil {
		t.Fatal(err)
	}
	if err := runtime.accounting.Settle(context.Background(), attempt, budget.Settlement{
		CommittedMicrosUSD: 7, ProviderInputTokens: 3, ProviderOutputTokens: 2,
		Outcome: "success", HTTPStatus: 200, LatencyMillis: 12,
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.accounting.Finalize(context.Background(), request, "success"); err != nil {
		t.Fatal(err)
	}
	before := dumpUsage(t, runtime)
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime, err = Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	after := dumpUsage(t, runtime)
	if before.Totals != after.Totals || len(after.Attempts) != 1 || len(after.Requests) != 1 {
		t.Fatalf("before=%#v after=%#v", before, after)
	}
	if after.Attempts[0].ProviderID != "provider_1" || after.Attempts[0].KeyID != "key_1" {
		t.Fatalf("usage metadata was not preserved: %#v", after.Attempts[0])
	}
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	cfg := config.Config{
		Version: config.SchemaVersion,
		Server: config.Server{
			GatewayListen:     "127.0.0.1:18080",
			AdminListen:       "127.0.0.1:18081",
			MetricsListen:     "127.0.0.1:19090",
			ReadHeaderTimeout: config.Duration(5 * time.Second),
			ReadBodyTimeout:   config.Duration(15 * time.Second),
			MaxHeaderBytes:    32768,
			MaxRequestBytes:   10 << 20,
		},
		Storage: config.Storage{
			DataDir:      filepath.Join(root, "data"),
			MetadataFile: "halro.db",
			MasterKey: config.MasterKey{
				Mode: config.MasterKeyModeFile,
				File: filepath.Join(root, "master.key"),
			},
		},
		Usage: config.Usage{Durability: "balanced", Timezone: "UTC"},
		Gateway: config.Gateway{
			RouteTotalTimeout:            config.Duration(2 * time.Minute),
			AttemptConnectTimeout:        config.Duration(5 * time.Second),
			AttemptResponseHeaderTimeout: config.Duration(time.Minute),
			DownstreamWriteTimeout:       config.Duration(15 * time.Second),
			StreamMaxDuration:            config.Duration(10 * time.Minute),
			MaxTotalAttempts:             3,
		},
		Metrics: config.Metrics{Enabled: false, RequireAuth: true},
	}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(config.LoadOptions{}); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A malformed CIDR is rejected by configuration validation, so the runtime is
// not supposed to see one. If it ever does, the answer has to be "refuse to
// start", not "trust a smaller set of proxies than the operator wrote down":
// that set decides whose X-Forwarded-For the Gateway believes.
func TestTrustedProxyCIDRsAreAllOrNothing(t *testing.T) {
	parsed, err := parsePrefixes([]string{"10.0.0.0/8", "192.168.0.0/16"})
	if err != nil || len(parsed) != 2 {
		t.Fatalf("valid prefixes: parsed=%v err=%v", parsed, err)
	}
	parsed, err = parsePrefixes([]string{"10.0.0.0/8", "not-a-cidr"})
	if err == nil {
		t.Fatalf("a malformed CIDR was silently dropped: parsed=%v", parsed)
	}
	if parsed != nil {
		t.Fatalf("a partial prefix set was returned alongside the error: %v", parsed)
	}
}
