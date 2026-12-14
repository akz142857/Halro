package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/ledger"
)

func TestExporterPublishesVerifiableIdempotentPartitions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "usage")
	exporter, err := NewExporter(root)
	if err != nil {
		t.Fatal(err)
	}
	firstDay := time.Date(2026, 7, 30, 23, 59, 0, 0, time.UTC)
	snapshot := exportFixture{Attempts: []AttemptEvent{
		{
			EventID: "event_1", RequestID: "request_1", AttemptID: "attempt_1",
			Sequence: 4, AttemptNumber: 1, ProjectID: "project_1", KeyID: "key_1",
			RouteID: "route_1", ProviderID: "provider_1", RequestedModel: "chat",
			OfferingID: domain.OfferingBigModelCodingPlan, ProfileID: domain.ProfileBigModelCNCodingChat,
			ProviderModel: "model_1", ProviderInputTokens: 3, ProviderOutputTokens: 2,
			CostMicrosUSD: ledger.MicrosUSD(7), StartedAt: firstDay.Add(-time.Second),
			CompletedAt: firstDay, Status: "success", HTTPStatus: 200,
			LatencyMillis: 1000,
		},
		{
			EventID: "event_2", RequestID: "request_2", AttemptID: "attempt_2",
			Sequence: 9, AttemptNumber: 2, ProjectID: "project_1", KeyID: "key_1",
			RouteID: "route_2", ProviderID: "provider_2", RequestedModel: "chat",
			ProviderModel: "model_2", ProviderInputTokens: 5, ProviderOutputTokens: 4,
			CostMicrosUSD: ledger.MicrosUSD(11), StartedAt: firstDay.Add(time.Minute),
			CompletedAt: firstDay.Add(time.Minute + time.Second), Status: "error",
			ErrorClass: "upstream_5xx", HTTPStatus: 503, LatencyMillis: 1000,
			RetryCount: 1, FallbackCount: 1,
		},
	}}
	manifest, err := exporter.Export(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.LastSequence != 9 || len(manifest.Files) != 2 {
		t.Fatalf("manifest=%#v", manifest)
	}
	if err := exporter.Verify(&snapshot); err != nil {
		t.Fatal(err)
	}
	if err := exporter.Verify(nil); err != nil {
		t.Fatal(err)
	}
	source := &countedAttemptSource{AttemptSource: snapshot}
	report, err := exporter.Reconcile(source)
	if err != nil {
		t.Fatal(err)
	}
	if source.walks != 1 {
		t.Fatalf("reconciliation read the attempt source %d times, want 1", source.walks)
	}
	if report.LedgerRecords != 2 || report.ParquetRecords != 2 ||
		report.Missing != 0 || report.Duplicates != 0 || report.Extra != 0 {
		t.Fatalf("reconciliation=%#v", report)
	}
	repeated, err := exporter.Export(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if len(repeated.Files) != 2 || repeated.LastSequence != manifest.LastSequence {
		t.Fatalf("idempotent export changed manifest: %#v", repeated)
	}
	for _, entry := range manifest.Files {
		info, err := os.Stat(filepath.Join(root, filepath.FromSlash(entry.Path)))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("unexpected parquet permissions: %o", info.Mode().Perm())
		}
	}
}

type countedAttemptSource struct {
	AttemptSource
	walks int
}

func (s *countedAttemptSource) AttemptsAfter(after uint64, visit func(AttemptEvent) error) error {
	s.walks++
	return s.AttemptSource.AttemptsAfter(after, visit)
}

func TestExporterReconciliationRejectsMissingAndDuplicateEventIDs(t *testing.T) {
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	t.Run("missing", func(t *testing.T) {
		exporter, err := NewExporter(filepath.Join(t.TempDir(), "usage"))
		if err != nil {
			t.Fatal(err)
		}
		exported := exportFixture{Attempts: []AttemptEvent{
			{EventID: "event_1", RequestID: "r1", AttemptID: "a1", Sequence: 1, ProjectID: "p", StartedAt: now, CompletedAt: now, Status: "success"},
			{EventID: "event_3", RequestID: "r3", AttemptID: "a3", Sequence: 3, ProjectID: "p", StartedAt: now, CompletedAt: now, Status: "success"},
		}}
		if _, err := exporter.Export(exported); err != nil {
			t.Fatal(err)
		}
		ledgerSnapshot := exported
		ledgerSnapshot.Attempts = append(ledgerSnapshot.Attempts,
			AttemptEvent{EventID: "event_2", RequestID: "r2", AttemptID: "a2", Sequence: 2, ProjectID: "p", StartedAt: now, CompletedAt: now, Status: "success"})
		if _, err := exporter.Reconcile(ledgerSnapshot); err == nil {
			t.Fatal("missing Parquet EventID was accepted")
		}
	})
	t.Run("duplicate", func(t *testing.T) {
		exporter, err := NewExporter(filepath.Join(t.TempDir(), "usage"))
		if err != nil {
			t.Fatal(err)
		}
		snapshot := exportFixture{Attempts: []AttemptEvent{
			{EventID: "duplicate", RequestID: "r1", AttemptID: "a1", Sequence: 1, ProjectID: "p", StartedAt: now, CompletedAt: now, Status: "success"},
			{EventID: "duplicate", RequestID: "r2", AttemptID: "a2", Sequence: 2, ProjectID: "p", StartedAt: now, CompletedAt: now, Status: "success"},
		}}
		if _, err := exporter.Export(snapshot); err != nil {
			t.Fatal(err)
		}
		if _, err := exporter.Reconcile(snapshot); err == nil {
			t.Fatal("duplicate Parquet EventID was accepted")
		}
	})
}

func TestExporterPublishesAndVerifiesEmptyManifest(t *testing.T) {
	exporter, err := NewExporter(filepath.Join(t.TempDir(), "usage"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := exporter.Export(exportFixture{})
	if err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaVersion != parquetSchemaVersion || manifest.LastSequence != 0 {
		t.Fatalf("manifest=%#v", manifest)
	}
	if err := exporter.Verify(nil); err != nil {
		t.Fatal(err)
	}
}

func TestExporterDetectsParquetTampering(t *testing.T) {
	root := filepath.Join(t.TempDir(), "usage")
	exporter, err := NewExporter(root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := exportFixture{Attempts: []AttemptEvent{{
		EventID: "event_1", RequestID: "request_1", AttemptID: "attempt_1",
		Sequence: 1, ProjectID: "project_1", StartedAt: time.Now().UTC(),
		CompletedAt: time.Now().UTC(), Status: "success",
	}}}
	manifest, err := exporter.Export(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, filepath.FromSlash(manifest.Files[0].Path))
	if err := os.WriteFile(path, []byte("not parquet"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exporter.Verify(&snapshot); err == nil {
		t.Fatal("expected tampering to be detected")
	}
}

func TestManifestBelowTheReadableRangeIsRefused(t *testing.T) {
	root := filepath.Join(t.TempDir(), "usage")
	exporter, err := NewExporter(root)
	if err != nil {
		t.Fatal(err)
	}
	// Schema 2 partitions used a different column set and were read through a
	// second struct with its own verify path. Two shapes for one thing is the
	// cost; refusing the older shape outright is what removes it. The refusal
	// has to be explicit rather than a misparse, so that an operator who
	// somehow has one is told why.
	stale := Manifest{SchemaVersion: parquetSchemaMinReadable - 1, LastSequence: 0}
	if err := exporter.commitManifest(stale); err != nil {
		t.Fatal(err)
	}
	if _, err := exporter.Export(exportFixture{}); err == nil {
		t.Fatal("a manifest below the readable range must be refused, not upgraded")
	}
	if err := exporter.Verify(nil); err == nil {
		t.Fatal("verification must refuse a manifest below the readable range")
	}
}

func TestExporterRefusesANewerManifestDuringConstruction(t *testing.T) {
	root := filepath.Join(t.TempDir(), "usage")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(Manifest{SchemaVersion: parquetSchemaVersion + 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewExporter(root); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("newer manifest did not fail startup construction: %v", err)
	}
}

// Every install running the previous release carries a schema 3 manifest, so the
// token-tier bump has to open and upgrade one rather than refuse it. Gating on
// an explicit {2, current} pair would reject exactly the installs being upgraded,
// and the failure would surface as a dead usage pipeline rather than a migration
// error.
func TestExporterUpgradesPreviousSchemaManifestRatherThanRejectingIt(t *testing.T) {
	for previous := parquetSchemaMinReadable; previous < parquetSchemaVersion; previous++ {
		root := filepath.Join(t.TempDir(), "usage")
		exporter, err := NewExporter(root)
		if err != nil {
			t.Fatal(err)
		}
		stale := Manifest{SchemaVersion: previous, LastSequence: 0}
		if err := exporter.commitManifest(stale); err != nil {
			t.Fatal(err)
		}
		snapshot := exportFixture{Attempts: []AttemptEvent{{
			EventID: "tiered", Sequence: 1, AttemptID: "a", ProjectID: "p",
			ProviderInputTokens: 100, ProviderOutputTokens: 10,
			ProviderCachedInputTokens: 80, ProviderCacheWriteInputTokens: 5, ProviderCacheWriteLongInputTokens: 3,
			ProviderReasoningTokens: 4, CostMicrosUSD: ledger.MicrosUSD(7),
		}}}
		upgraded, err := exporter.Export(snapshot)
		if err != nil {
			t.Fatalf("schema %d manifest was rejected instead of upgraded: %v", previous, err)
		}
		if upgraded.SchemaVersion != parquetSchemaVersion {
			t.Fatalf("schema %d manifest upgraded to %d", previous, upgraded.SchemaVersion)
		}
		if err := exporter.Verify(&snapshot); err != nil {
			t.Fatalf("schema %d upgrade did not verify: %v", previous, err)
		}
	}
}

// The tiers are a breakdown of the totals, so a round trip must return them
// intact rather than folding them in or dropping them.
func TestExportedRowsPreserveProviderTokenTiers(t *testing.T) {
	root := filepath.Join(t.TempDir(), "usage")
	exporter, err := NewExporter(root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := exportFixture{Attempts: []AttemptEvent{{
		EventID: "tiered", Sequence: 1, AttemptID: "a", ProjectID: "p",
		ProviderInputTokens: 100, ProviderOutputTokens: 10,
		ProviderCachedInputTokens: 80, ProviderCacheWriteInputTokens: 5, ProviderCacheWriteLongInputTokens: 3,
		ProviderReasoningTokens: 4, CostMicrosUSD: ledger.MicrosUSD(7),
	}}}
	manifest, err := exporter.Export(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 1 {
		t.Fatalf("manifest files=%d", len(manifest.Files))
	}
	rows, err := readAttemptRows(
		filepath.Join(root, filepath.FromSlash(manifest.Files[0].Path)),
		manifest.Files[0].Format,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows=%d", len(rows))
	}
	row := rows[0]
	if row.ProviderCachedInputTokens != 80 || row.ProviderCacheWriteInputTokens != 5 || row.ProviderCacheWriteLongInputTokens != 3 || row.ProviderReasoningTokens != 4 {
		t.Fatalf("tiers were not round-tripped: %#v", row)
	}
	// The tiers partition the input total; a reader that summed them onto it
	// would double-count the cached span.
	if row.ProviderInputTokens != 100 {
		t.Fatalf("input total changed to %d", row.ProviderInputTokens)
	}
}

func TestExportedRowsPreserveRunAttribution(t *testing.T) {
	root := filepath.Join(t.TempDir(), "usage")
	exporter, err := NewExporter(root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := exportFixture{Attempts: []AttemptEvent{{
		EventID: "attributed", RequestID: "req_1", AttemptID: "att_1", Sequence: 1,
		ProjectID: "p", WorkUnitID: "wku_1", RunID: "run_1",
		StartedAt: time.Now().UTC(), CompletedAt: time.Now().UTC(), Status: "success",
		CostMicrosUSD: ledger.MicrosUSD(0),
	}}}
	manifest, err := exporter.Export(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := readAttemptRows(filepath.Join(root, filepath.FromSlash(manifest.Files[0].Path)), manifest.Files[0].Format)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].WorkUnitID != "wku_1" || rows[0].RunID != "run_1" {
		t.Fatalf("exported attribution=%#v", rows)
	}
	legacy := narrowToSchema(rows[0], 5)
	if legacy.WorkUnitID != "" || legacy.RunID != "" {
		t.Fatalf("schema 5 narrowing retained new fields: %#v", legacy)
	}
}

func TestExporterPrunesOnlyExpiredPartitions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "usage")
	exporter, err := NewExporter(root)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	recent := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	snapshot := exportFixture{Attempts: []AttemptEvent{
		{EventID: "old", RequestID: "r1", AttemptID: "a1", Sequence: 2,
			ProjectID: "p", StartedAt: old, CompletedAt: old, Status: "success"},
		{EventID: "recent", RequestID: "r2", AttemptID: "a2", Sequence: 5,
			ProjectID: "p", StartedAt: recent, CompletedAt: recent, Status: "success"},
	}}
	manifest, err := exporter.Export(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(root, filepath.FromSlash(manifest.Files[0].Path))
	report, err := exporter.PruneBefore(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if report.FilesRemoved != 1 || report.RowsRemoved != 1 {
		t.Fatalf("report=%#v", report)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("expired parquet still exists: %v", err)
	}
	if err := exporter.Verify(&snapshot); err != nil {
		t.Fatal(err)
	}
}

// TestVerifyAcceptsRowsWrittenAtThePreviousSchema is the shape a real install
// has and the shape the fixtures did not: partitions are never rewritten, so
// after a schema bump every row already on disk still carries the version it
// was written under. The upgrade test above starts from an empty manifest and
// then writes fresh rows, so every row it verifies is at the current version —
// it exercises the manifest gate and never the row check. Demanding the
// current version per row turned a bump into a failed verification for exactly
// the installs that have history, while a brand new one passed.
func TestVerifyAcceptsRowsWrittenAtThePreviousSchema(t *testing.T) {
	root := filepath.Join(t.TempDir(), "usage")
	exporter, err := NewExporter(root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := exportFixture{Attempts: []AttemptEvent{{
		EventID: "event_1", RequestID: "request_1", AttemptID: "attempt_1",
		Sequence: 1, ProjectID: "project_1", StartedAt: time.Now().UTC(),
		CompletedAt: time.Now().UTC(), Status: "success",
		ProviderInputTokens: 100, ProviderOutputTokens: 10, ProviderCacheWriteInputTokens: 5,
	}}}
	manifest, err := exporter.Export(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	// Rewrite the partition with the physical schema-8 row type. This is not a
	// current row carrying an old version stamp: the schema-9 column does not
	// exist in the Parquet file at all, which is what an upgraded installation
	// actually opens.
	path := filepath.Join(root, filepath.FromSlash(manifest.Files[0].Path))
	rows, err := readAttemptRows(path, manifest.Files[0].format())
	if err != nil {
		t.Fatal(err)
	}
	rows[0].SchemaVersion = parquetSchemaVersion - 1
	encoded, err := json.Marshal(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	var oldRow parquetAttemptSchema8
	if err := json.Unmarshal(encoded, &oldRow); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := parquet.NewGenericWriter[parquetAttemptSchema8](file, parquet.Compression(&zstd.Codec{}))
	if _, err := writer.Write([]parquetAttemptSchema8{oldRow}); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	checksum, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Files[0].SHA256 = checksum
	manifest.Files[0].SchemaVersion = parquetSchemaVersion - 1
	if err := exporter.commitManifest(manifest); err != nil {
		t.Fatal(err)
	}

	stored, err := readAttemptRows(path, manifest.Files[0].format())
	if err != nil || len(stored) != 1 || stored[0].ProviderCacheWriteLongInputTokens != 0 {
		t.Fatalf("read old row: len=%d err=%v", len(stored), err)
	}
	if err := exporter.Verify(&snapshot); err != nil {
		t.Fatalf("rows written at schema %d must still verify: %v", parquetSchemaVersion-1, err)
	}

	// A crash may leave the same old partition on disk before committing the
	// manifest. An upgraded exporter should reuse it and report its real schema.
	if err := os.Remove(filepath.Join(root, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	recovered, err := exporter.Export(snapshot)
	if err != nil || len(recovered.Files) != 1 || recovered.Files[0] != manifest.Files[0] {
		t.Fatalf("resume with old orphan: manifest=%#v err=%v", recovered, err)
	}
	if err := exporter.Verify(snapshot); err != nil {
		t.Fatalf("recovered orphan did not verify: %v", err)
	}
	snapshot.Attempts[0].ProviderCacheWriteLongInputTokens = 2
	if err := exporter.Verify(snapshot); err == nil || !strings.Contains(err.Error(), "content mismatch") {
		t.Fatalf("legacy partition lost a known long-write count: %v", err)
	}
}

func TestOldOrphanCannotDiscardLongWriteTokens(t *testing.T) {
	expected := parquetAttempt{SchemaVersion: parquetSchemaVersion, EventID: "event", ProviderCacheWriteInputTokens: 7, ProviderCacheWriteLongInputTokens: 2}
	existing := narrowToSchema(expected, 8)
	if _, ok := matchingOrphanSchema([]parquetAttempt{existing}, []parquetAttempt{expected}); ok {
		t.Fatal("reused schema 8 orphan with missing long-write usage")
	}
}

// parquetAttemptSchema8 is the actual predecessor layout. Keep it separate
// from parquetAttempt so adding a field to the current row cannot silently make
// the upgrade fixture current again.
type parquetAttemptSchema8 struct {
	SchemaVersion                 int32  `parquet:"schema_version" json:"schema_version"`
	EventID                       string `parquet:"event_id,dict" json:"event_id"`
	RequestID                     string `parquet:"request_id,dict" json:"request_id"`
	AttemptID                     string `parquet:"attempt_id,dict" json:"attempt_id"`
	Sequence                      int64  `parquet:"sequence,delta" json:"sequence"`
	AttemptNumber                 int32  `parquet:"attempt_number" json:"attempt_number"`
	ProjectID                     string `parquet:"project_id,dict" json:"project_id"`
	WorkUnitID                    string `parquet:"work_unit_id,dict" json:"work_unit_id"`
	RunID                         string `parquet:"run_id,dict" json:"run_id"`
	KeyID                         string `parquet:"key_id,dict" json:"key_id"`
	RouteID                       string `parquet:"route_id,dict" json:"route_id"`
	DeploymentID                  string `parquet:"deployment_id,dict" json:"deployment_id"`
	ProviderID                    string `parquet:"provider_id,dict" json:"provider_id"`
	OfferingID                    string `parquet:"offering_id,dict" json:"offering_id"`
	ProfileID                     string `parquet:"profile_id,dict" json:"profile_id"`
	AccountRegionID               string `parquet:"account_region_id,dict" json:"account_region_id"`
	RequestedModel                string `parquet:"requested_model,dict" json:"requested_model"`
	ProviderModel                 string `parquet:"provider_model,dict" json:"provider_model"`
	ProviderInputTokens           int64  `parquet:"provider_input_tokens" json:"provider_input_tokens"`
	ProviderOutputTokens          int64  `parquet:"provider_output_tokens" json:"provider_output_tokens"`
	ProviderCachedInputTokens     int64  `parquet:"provider_cached_input_tokens" json:"provider_cached_input_tokens"`
	ProviderCacheWriteInputTokens int64  `parquet:"provider_cache_write_input_tokens" json:"provider_cache_write_input_tokens"`
	ProviderReasoningTokens       int64  `parquet:"provider_reasoning_tokens" json:"provider_reasoning_tokens"`
	PreparedOutputTokens          int64  `parquet:"prepared_output_tokens" json:"prepared_output_tokens"`
	CostMicrosUSD                 int64  `parquet:"cost_micros_usd" json:"cost_micros_usd"`
	CostKnown                     bool   `parquet:"cost_known" json:"cost_known"`
	PriceEvidenceStatus           string `parquet:"price_evidence_status,dict" json:"price_evidence_status"`
	CostValueStatus               string `parquet:"cost_value_status,dict" json:"cost_value_status"`
	BillingMode                   string `parquet:"billing_mode,dict" json:"billing_mode"`
	PriceSnapshotJSON             string `parquet:"price_snapshot_json" json:"price_snapshot_json"`
	InputCostMicrosUSD            int64  `parquet:"input_cost_micros_usd" json:"input_cost_micros_usd"`
	OutputCostMicrosUSD           int64  `parquet:"output_cost_micros_usd" json:"output_cost_micros_usd"`
	FixedCostMicrosUSD            int64  `parquet:"fixed_cost_micros_usd" json:"fixed_cost_micros_usd"`
	TokenUsageSource              string `parquet:"token_usage_source,dict" json:"token_usage_source"`
	CostEstimated                 bool   `parquet:"cost_estimated" json:"cost_estimated"`
	TokensEstimated               bool   `parquet:"tokens_estimated" json:"tokens_estimated"`
	StartedAtMicros               int64  `parquet:"started_at_utc,timestamp(microsecond)" json:"started_at_utc"`
	CompletedAtMicros             int64  `parquet:"completed_at_utc,timestamp(microsecond)" json:"completed_at_utc"`
	Status                        string `parquet:"status,dict" json:"status"`
	ErrorClass                    string `parquet:"error_class,dict" json:"error_class"`
	HTTPStatus                    int32  `parquet:"http_status" json:"http_status"`
	ProviderCode                  string `parquet:"provider_code,dict" json:"provider_code"`
	ProviderFailureReason         string `parquet:"provider_failure_reason,dict" json:"provider_failure_reason"`
	ProviderRequestID             string `parquet:"provider_request_id" json:"provider_request_id"`
	FailurePhase                  string `parquet:"failure_phase,dict" json:"failure_phase"`
	Retryable                     bool   `parquet:"retryable" json:"retryable"`
	Ambiguous                     bool   `parquet:"ambiguous" json:"ambiguous"`
	FailureSemanticsRecorded      bool   `parquet:"failure_semantics_recorded" json:"failure_semantics_recorded"`
	LatencyMillis                 int64  `parquet:"latency_millis" json:"latency_millis"`
	RetryCount                    int32  `parquet:"retry_count" json:"retry_count"`
	FallbackCount                 int32  `parquet:"fallback_count" json:"fallback_count"`
}
