package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/budget"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/usage"
)

// Fixtures for the usage archive: traffic written straight into the usage
// history at a chosen time, so retention and partitioning can be exercised
// without waiting for real days to pass.

func seedRetentionUsage(t *testing.T, runtime *Runtime, requests int, at time.Time) {
	t.Helper()
	// The opening build replays the Ledger into the same aggregate; seeding
	// waits for it and continues above where it ended.
	syncUsageHistory(t, runtime)
	sequence := runtime.usage.Watermark().Sequence
	for index := range requests {
		requestID := fmt.Sprintf("req_retention_%04d", index)
		occurred := at.Add(time.Duration(index) * time.Second)
		for _, event := range []ledger.Event{
			{
				EventID: requestID + "_accepted", Kind: ledger.EventRequestAccepted,
				RequestID: requestID, ProjectID: "project_1", PeriodID: "2026-09-01",
				RequestedModel: "chat", OccurredAt: occurred,
			},
			{
				EventID: requestID + "_settled", Kind: ledger.EventAttemptSettled,
				RequestID: requestID, AttemptID: requestID + ":1", AttemptNumber: 1,
				ProjectID: "project_1", PeriodID: "2026-09-01", ProviderID: "provider_1",
				DeploymentID: "dep_1", ProviderModel: "gpt-4o", RequestedModel: "chat",
				OccurredAt: occurred, Outcome: "success",
				CommittedMicrosUSD:  ledger.MicrosUSD(100),
				ProviderInputTokens: 10, ProviderOutputTokens: 5,
			},
			{
				EventID: requestID + "_final", Kind: ledger.EventRequestFinalized,
				RequestID: requestID, ProjectID: "project_1", PeriodID: "2026-09-01",
				RequestedModel: "chat", OccurredAt: occurred.Add(time.Second), Outcome: "success",
			},
		} {
			sequence++
			if err := runtime.usage.Apply(ledger.Record{
				Generation: 1,
				Sequence:   sequence, Offset: int64(sequence * 100), Event: event,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := runtime.usage.Flush(); err != nil {
		t.Fatal(err)
	}
}

// The archive's own retention, on the maintenance tick rather than in a command
// nobody runs. It used to require stopping the gateway — it takes the data
// directory lock — so the setting shipped since the beginning did nothing on an
// instance that stayed up.
func TestTheArchiveIsPrunedWithoutStoppingTheGateway(t *testing.T) {
	cfg := testConfig(t)
	cfg.Usage.RetentionDays = 30
	cfg.Usage.ConsoleWindowDays = 30
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	if err := BootstrapAdmin(context.Background(), cfg, "admin", []byte("correct horse battery staple")); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()

	// One partition well outside the archive's retention.
	seedRetentionUsage(t, runtime, 4, time.Now().UTC().AddDate(0, 0, -90))
	runtime.exportUsageParquet()
	before, err := runtime.usageExporter.LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Files) == 0 {
		t.Fatal("nothing was exported, so this test proves nothing")
	}

	runtime.pruneUsageArchive()
	after, err := runtime.usageExporter.LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Files) != 0 {
		t.Fatalf("%d partitions survived past the retention window", len(after.Files))
	}
	// And the archive is still internally consistent after the sweep, which is
	// what `halro usage verify` and doctor check.
	if err := runtime.usageExporter.Verify(nil); err != nil {
		t.Fatalf("the pruned archive does not verify: %v", err)
	}
}

func TestRecoveredUsageSurvivesPruningAndBackup(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.ModelCatalog.Enabled = false
	cfg.Usage.RetentionDays = 1
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(Initialize(cfg))
	open := func() *Runtime {
		t.Helper()
		r, err := Open(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		check(err)
		t.Cleanup(func() { r.Close() })
		return r
	}
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	check(os.WriteFile(configPath, []byte("version: 2\n"), 0o600))
	backup := func(c config.Config) error {
		path := filepath.Join(t.TempDir(), "backup.hmbk")
		key := bytes.Repeat([]byte{0x38}, 32)
		if _, err := CreateBackup(ctx, c, configPath, path, key); err != nil {
			return err
		}
		_, err := VerifyBackup(path, key)
		return err
	}
	verify := func(c config.Config) {
		t.Helper()
		report, err := VerifyUsage(ctx, c)
		check(err)
		if report.LedgerRecords != 3 || report.ParquetRecords != 3 {
			t.Fatalf("expected B, recovered A, C: %+v", report)
		}
		check(backup(c))
	}

	// A starts before the cutoff. B settles first. Keep B a day inside the
	// window so a UTC midnight during the test cannot make B eligible too.
	cutoff := usage.RetentionCutoff(time.Now(), cfg.Usage.RetentionDays).Truncate(24 * time.Hour)
	now := cutoff.Add(-time.Second)
	r := open()
	manager, err := budget.NewWithOptions(r.ledger, r.state, r.periods, budget.Options{
		Now: func() time.Time { return now },
	})
	check(err)
	manager.AddObserver(r.usageCollector.Observe)
	request, err := manager.BeginRequestDetailed(ctx, "project_1", "key_1", "request_A", "chat")
	check(err)
	attempt, err := manager.ReserveAttemptDetailed(ctx, request, 1_000, 100, budget.AttemptMetadata{
		RouteID: "route_1", ProviderID: "provider_1", ProviderModel: "model_1", AttemptNumber: 1,
		PreparedInputTokens: 2, PreparedOutputTokens: 3,
	})
	check(err)
	check(manager.MarkStarted(ctx, attempt))
	now = cutoff.Add(24*time.Hour + time.Second)
	billOneRequest(t, &Runtime{accounting: manager}, "request_B")
	syncUsageHistory(t, r)
	check(r.Close())

	r = open() // Recovery settles A with its original timestamp, after B.
	billOneRequest(t, r, "request_C")
	syncUsageHistory(t, r)
	r.exportUsageParquet()
	manifest, err := r.usageExporter.LoadManifest()
	check(err)
	if len(manifest.Files) != 3 || manifest.Files[1].Date >= cutoff.Format("2006-01-02") {
		t.Fatalf("missing late settlement between retained files: %+v", manifest)
	}
	r.pruneUsageArchive()
	check(r.Close())
	check(open().Close())
	verify(cfg)
	report, err := PruneUsage(ctx, cfg, cutoff)
	check(err)
	if report.FilesRemoved != 0 {
		t.Fatalf("offline prune removed a late settlement: %+v", report)
	}
	verify(cfg)

	// Reproduce an old prune's hole. A genuine gap must still stop both
	// verification and backup. Recreate the archive on a stopped copy and
	// check it against the Ledger before replacing the damaged derivative.
	manifest.Files = []usage.ManifestFile{manifest.Files[0], manifest.Files[2]}
	payload, err := json.Marshal(manifest)
	check(err)
	check(os.WriteFile(filepath.Join(cfg.UsagePath(), "manifest.json"), payload, 0o600))
	if _, err := VerifyUsage(ctx, cfg); err == nil || !strings.Contains(err.Error(), "missing event") {
		t.Fatalf("verify with missing settlement: %v", err)
	}
	if err := backup(cfg); err == nil || !strings.Contains(err.Error(), "missing event") {
		t.Fatalf("backup with missing settlement: %v", err)
	}
	staged := cfg
	staged.Storage.DataDir = filepath.Join(t.TempDir(), "staged")
	copyTestTree(t, cfg.Storage.DataDir, staged.Storage.DataDir)
	check(os.Rename(staged.UsagePath(), filepath.Join(t.TempDir(), "damaged-copy")))
	_, err = CompactUsage(ctx, staged)
	check(err)
	_, err = PruneUsage(ctx, staged, cutoff)
	check(err)
	verify(staged)
	check(os.Rename(cfg.UsagePath(), filepath.Join(t.TempDir(), "original")))
	check(os.Rename(staged.UsagePath(), cfg.UsagePath()))
	verify(cfg)
}

// Partitions carry an explicit codec now. The assertion is on what a reader
// gets back rather than on the bytes: a partition written with one codec and
// read with another is the failure that matters, and the codec is recorded per
// column chunk inside the file.
func TestExportedPartitionsStillReadBackAfterTheCodecChange(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	if err := BootstrapAdmin(context.Background(), cfg, "admin", []byte("correct horse battery staple")); err != nil {
		t.Fatal(err)
	}
	runtime, err := Open(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()

	seedRetentionUsage(t, runtime, 20, time.Now().UTC().Add(-time.Hour))
	runtime.exportUsageParquet()
	if err := runtime.usageExporter.Verify(runtime.usage.History()); err != nil {
		t.Fatalf("a compressed partition does not verify against the history: %v", err)
	}
	report, err := runtime.usageExporter.Reconcile(runtime.usage.History())
	if err != nil {
		t.Fatalf("a compressed partition does not reconcile: %v", err)
	}
	if report.ParquetRecords != 20 || report.LedgerRecords != 20 {
		t.Fatalf("reconciliation = %#v", report)
	}
}
