package usage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"

	"github.com/akz142857/Halro/internal/durable"
)

// Schema 11 adds the mixed estimated input subset. Schema 10 added mixed
// estimated output and video duration.
//
// Schema 9 adds the long-lived subset of cache writes. Older rows read as zero.
//
// Schema 8 adds account-region attribution and canonical provider failure
// semantics. Rows written under schema 7 decode with those columns empty or
// false.
//
// Schema 7 adds Provider Offering and Profile attribution. Rows written under
// schema 6 decode with both columns empty, preserving older history while
// making product-level fallback and spend distinguishable for new attempts.
//
// Schema 6 adds nullable Work Unit and Run attribution. Rows written under
// schema 5 decode with both columns empty, preserving ungoverned history.
//
// Schema 5 adds the upstream's own identifiers for a failed attempt — the
// provider code, the provider request ID, and the phase the failure happened in
// — so history keeps what a support ticket to the upstream is built out of.
// Rows written under schema 4 decode with those columns empty, which reads as
// "not recorded", and the console says exactly that rather than showing an
// "unknown" nobody can act on.
//
// Schema 4 added the provider token tiers: the cache-read, cache-write, and
// reasoning spans that partition the input and output totals. Rows written under
// schema 3 decode with those columns zero, which reads correctly as "no tier
// reported" rather than as a tier of size zero.
const parquetSchemaVersion = 11

// parquetSchemaMinReadable is the oldest manifest this build still opens. Every
// version from here to parquetSchemaVersion is accepted and upgraded in place;
// gating on an explicit pair instead is how a bump silently locks out the
// installs written by the version before it.
const parquetSchemaMinReadable = 3

func supportedManifestSchema(version int) bool {
	return version >= parquetSchemaMinReadable && version <= parquetSchemaVersion
}

// Export format (ADR 0017): what new partitions are written as. Existing
// partitions are never rewritten to a different format.
const (
	FormatParquet = "parquet"
	FormatNDJSON  = "ndjson"
)

type parquetAttempt struct {
	SchemaVersion                     int32  `parquet:"schema_version" json:"schema_version"`
	EventID                           string `parquet:"event_id,dict" json:"event_id"`
	RequestID                         string `parquet:"request_id,dict" json:"request_id"`
	AttemptID                         string `parquet:"attempt_id,dict" json:"attempt_id"`
	Sequence                          int64  `parquet:"sequence,delta" json:"sequence"`
	AttemptNumber                     int32  `parquet:"attempt_number" json:"attempt_number"`
	ProjectID                         string `parquet:"project_id,dict" json:"project_id"`
	WorkUnitID                        string `parquet:"work_unit_id,dict" json:"work_unit_id"`
	RunID                             string `parquet:"run_id,dict" json:"run_id"`
	KeyID                             string `parquet:"key_id,dict" json:"key_id"`
	RouteID                           string `parquet:"route_id,dict" json:"route_id"`
	DeploymentID                      string `parquet:"deployment_id,dict" json:"deployment_id"`
	ProviderID                        string `parquet:"provider_id,dict" json:"provider_id"`
	OfferingID                        string `parquet:"offering_id,dict" json:"offering_id"`
	ProfileID                         string `parquet:"profile_id,dict" json:"profile_id"`
	AccountRegionID                   string `parquet:"account_region_id,dict" json:"account_region_id"`
	RequestedModel                    string `parquet:"requested_model,dict" json:"requested_model"`
	ProviderModel                     string `parquet:"provider_model,dict" json:"provider_model"`
	ProviderInputTokens               int64  `parquet:"provider_input_tokens" json:"provider_input_tokens"`
	ProviderOutputTokens              int64  `parquet:"provider_output_tokens" json:"provider_output_tokens"`
	ProviderCachedInputTokens         int64  `parquet:"provider_cached_input_tokens" json:"provider_cached_input_tokens"`
	ProviderCacheWriteInputTokens     int64  `parquet:"provider_cache_write_input_tokens" json:"provider_cache_write_input_tokens"`
	ProviderCacheWriteLongInputTokens int64  `parquet:"provider_cache_write_long_input_tokens" json:"provider_cache_write_long_input_tokens"`
	ProviderReasoningTokens           int64  `parquet:"provider_reasoning_tokens" json:"provider_reasoning_tokens"`
	PreparedOutputTokens              int64  `parquet:"prepared_output_tokens" json:"prepared_output_tokens"`
	CostMicrosUSD                     int64  `parquet:"cost_micros_usd" json:"cost_micros_usd"`
	CostKnown                         bool   `parquet:"cost_known" json:"cost_known"`
	PriceEvidenceStatus               string `parquet:"price_evidence_status,dict" json:"price_evidence_status"`
	CostValueStatus                   string `parquet:"cost_value_status,dict" json:"cost_value_status"`
	BillingMode                       string `parquet:"billing_mode,dict" json:"billing_mode"`
	PriceSnapshotJSON                 string `parquet:"price_snapshot_json" json:"price_snapshot_json"`
	InputCostMicrosUSD                int64  `parquet:"input_cost_micros_usd" json:"input_cost_micros_usd"`
	OutputCostMicrosUSD               int64  `parquet:"output_cost_micros_usd" json:"output_cost_micros_usd"`
	FixedCostMicrosUSD                int64  `parquet:"fixed_cost_micros_usd" json:"fixed_cost_micros_usd"`
	TokenUsageSource                  string `parquet:"token_usage_source,dict" json:"token_usage_source"`
	CostEstimated                     bool   `parquet:"cost_estimated" json:"cost_estimated"`
	VideoSeconds                      int64  `parquet:"video_seconds" json:"video_seconds"`
	EstimatedInputTokens              int64  `parquet:"estimated_input_tokens" json:"estimated_input_tokens"`
	EstimatedOutputTokens             int64  `parquet:"estimated_output_tokens" json:"estimated_output_tokens"`
	TokensEstimated                   bool   `parquet:"tokens_estimated" json:"tokens_estimated"`
	StartedAtMicros                   int64  `parquet:"started_at_utc,timestamp(microsecond)" json:"started_at_utc"`
	CompletedAtMicros                 int64  `parquet:"completed_at_utc,timestamp(microsecond)" json:"completed_at_utc"`
	Status                            string `parquet:"status,dict" json:"status"`
	ErrorClass                        string `parquet:"error_class,dict" json:"error_class"`
	HTTPStatus                        int32  `parquet:"http_status" json:"http_status"`
	ProviderCode                      string `parquet:"provider_code,dict" json:"provider_code"`
	ProviderFailureReason             string `parquet:"provider_failure_reason,dict" json:"provider_failure_reason"`
	ProviderRequestID                 string `parquet:"provider_request_id" json:"provider_request_id"`
	FailurePhase                      string `parquet:"failure_phase,dict" json:"failure_phase"`
	Retryable                         bool   `parquet:"retryable" json:"retryable"`
	Ambiguous                         bool   `parquet:"ambiguous" json:"ambiguous"`
	FailureSemanticsRecorded          bool   `parquet:"failure_semantics_recorded" json:"failure_semantics_recorded"`
	LatencyMillis                     int64  `parquet:"latency_millis" json:"latency_millis"`
	RetryCount                        int32  `parquet:"retry_count" json:"retry_count"`
	FallbackCount                     int32  `parquet:"fallback_count" json:"fallback_count"`
}

type Manifest struct {
	SchemaVersion int            `json:"schema_version"`
	LastSequence  uint64         `json:"last_sequence"`
	Files         []ManifestFile `json:"files"`
	// Committed together with Files. These are no longer part of the
	// retained archive, but their removal may still need to be retried.
	PendingDeletes []ManifestFile `json:"pending_deletes,omitempty"`
}

type ManifestFile struct {
	SchemaVersion int    `json:"schema_version,omitempty"`
	Path          string `json:"path"`
	Date          string `json:"date"`
	SHA256        string `json:"sha256"`
	MinSequence   uint64 `json:"min_sequence"`
	MaxSequence   uint64 `json:"max_sequence"`
	Records       int64  `json:"records"`
	InputTokens   int64  `json:"input_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
	CostMicrosUSD int64  `json:"cost_micros_usd"`
	// Format is the physical container this partition is stored in (ADR
	// 0017). Empty decodes as FormatParquet — every manifest written before
	// this field existed only ever held Parquet partitions.
	Format string `json:"format,omitempty"`
}

func (f ManifestFile) format() string {
	if f.Format == "" {
		return FormatParquet
	}
	return f.Format
}

type Exporter struct {
	root   string
	format string
}

// Options configures what NewExporterWithOptions writes new partitions as.
// The zero value writes Parquet, matching NewExporter's historical behavior.
type Options struct {
	Format string
}

type RetentionReport struct {
	Cutoff       string `json:"cutoff"`
	FilesRemoved int    `json:"files_removed"`
	RowsRemoved  int64  `json:"rows_removed"`
}

type ReconciliationReport struct {
	LedgerRecords  int64 `json:"ledger_records"`
	ParquetRecords int64 `json:"parquet_records"`
	Missing        int64 `json:"missing"`
	Duplicates     int64 `json:"duplicates"`
	Extra          int64 `json:"extra"`
}

func NewExporter(root string) (*Exporter, error) {
	return NewExporterWithOptions(root, Options{})
}

func NewExporterWithOptions(root string, options Options) (*Exporter, error) {
	if !filepath.IsAbs(root) {
		return nil, errors.New("usage export directory must be absolute")
	}
	format := options.Format
	if format == "" {
		format = FormatParquet
	}
	if format != FormatParquet && format != FormatNDJSON {
		return nil, fmt.Errorf("usage export format %q is not supported", format)
	}
	exporter := &Exporter{root: filepath.Clean(root), format: format}
	// Runtime construction happens before any listener is bound. Validate an
	// existing manifest here rather than waiting for the first maintenance
	// export, where an incompatible data directory would otherwise look ready
	// while Usage only emitted periodic warnings.
	manifest, err := exporter.LoadManifest()
	if err == nil {
		if !supportedManifestSchema(manifest.SchemaVersion) {
			return nil, fmt.Errorf("usage manifest schema version %d is not supported", manifest.SchemaVersion)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return exporter, nil
}

// AttemptSource yields stored attempts in ledger order. history.db is the one
// the running instance exports from.
type AttemptSource interface {
	AttemptsAfter(after uint64, visit func(AttemptEvent) error) error
}

// exportChunkRows bounds one partition file, and with it what an export holds
// in memory at once.
const exportChunkRows = 50000

func (e *Exporter) Export(source AttemptSource) (Manifest, error) {
	manifest, err := e.LoadManifest()
	manifestMissing := errors.Is(err, os.ErrNotExist)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Manifest{}, err
	}
	if manifestMissing {
		manifest = Manifest{SchemaVersion: parquetSchemaVersion}
	}
	if !supportedManifestSchema(manifest.SchemaVersion) {
		return Manifest{}, fmt.Errorf("usage manifest schema version %d is not supported", manifest.SchemaVersion)
	}
	manifestUpgraded := manifest.SchemaVersion != parquetSchemaVersion
	if manifestUpgraded {
		// Stamp the files with the version they were actually written under
		// before the manifest moves forward, so a reader can still tell which
		// columns a given partition is expected to carry.
		previous := manifest.SchemaVersion
		for index := range manifest.Files {
			if manifest.Files[index].SchemaVersion == 0 {
				manifest.Files[index].SchemaVersion = previous
			}
		}
		manifest.SchemaVersion = parquetSchemaVersion
	}
	// Attempts arrive in ledger order and are cut into partitions as they
	// come: a new file when the date changes or the chunk is full. Only one
	// chunk is held at a time, so the first export of a long history costs a
	// chunk of memory rather than the history.
	exported := false
	var chunk []AttemptEvent
	chunkDate := ""
	publish := func() error {
		if len(chunk) == 0 {
			return nil
		}
		entry, err := e.publishPartition(chunkDate, chunk)
		if err != nil {
			return err
		}
		manifest.Files = append(manifest.Files, entry)
		if entry.MaxSequence > manifest.LastSequence {
			manifest.LastSequence = entry.MaxSequence
		}
		chunk, exported = chunk[:0], true
		return nil
	}
	if err := source.AttemptsAfter(manifest.LastSequence, func(attempt AttemptEvent) error {
		date := attempt.CompletedAt.UTC().Format("2006-01-02")
		if date != chunkDate || len(chunk) >= exportChunkRows {
			if err := publish(); err != nil {
				return err
			}
			chunkDate = date
		}
		chunk = append(chunk, attempt)
		return nil
	}); err != nil {
		return Manifest{}, err
	}
	if err := publish(); err != nil {
		return Manifest{}, err
	}
	if !exported {
		if manifestMissing || manifestUpgraded {
			if err := e.commitManifest(manifest); err != nil {
				return Manifest{}, err
			}
		}
		return manifest, nil
	}
	manifest.sortBySequence()
	if err := e.commitManifest(manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

func (m Manifest) sortBySequence() {
	sort.Slice(m.Files, func(i, j int) bool {
		return m.Files[i].MinSequence < m.Files[j].MinSequence
	})
}

func (e *Exporter) LoadManifest() (Manifest, error) {
	payload, err := os.ReadFile(filepath.Join(e.root, "manifest.json"))
	if err != nil {
		return Manifest{}, err
	}
	var manifest Manifest
	if err := json.Unmarshal(payload, &manifest); err != nil {
		return Manifest{}, fmt.Errorf("decode usage manifest: %w", err)
	}
	return manifest, nil
}

func (e *Exporter) Verify(source AttemptSource) error {
	_, err := e.verify(source)
	return err
}

// Reconcile verifies checksums, schemas, summaries, duplicate Event IDs and
// the retained Ledger-to-Parquet set before returning explicit zero-difference
// counts suitable for an offline release/operations gate.
func (e *Exporter) Reconcile(source AttemptSource) (ReconciliationReport, error) {
	if source == nil {
		return ReconciliationReport{}, errors.New("usage reconciliation requires a Ledger attempt source")
	}
	return e.verify(source)
}

func (e *Exporter) verify(source AttemptSource) (ReconciliationReport, error) {
	manifest, err := e.LoadManifest()
	if err != nil {
		return ReconciliationReport{}, err
	}
	if !supportedManifestSchema(manifest.SchemaVersion) {
		return ReconciliationReport{}, fmt.Errorf("usage manifest schema version %d is not supported", manifest.SchemaVersion)
	}
	seen := make(map[string]struct{})
	var canonicalRows map[string]parquetAttempt
	if source != nil {
		canonicalRows = make(map[string]parquetAttempt)
	}
	var lastSequence uint64
	var firstRetainedSequence uint64
	var report ReconciliationReport
	for _, entry := range manifest.Files {
		path, err := e.safeManifestPath(entry.Path)
		if err != nil {
			return ReconciliationReport{}, err
		}
		checksum, err := fileSHA256(path)
		if err != nil {
			return ReconciliationReport{}, err
		}
		if checksum != entry.SHA256 {
			return ReconciliationReport{}, fmt.Errorf("usage parquet checksum mismatch: %s", entry.Path)
		}
		rows, readErr := readAttemptRows(path, entry.format())
		if readErr != nil {
			return ReconciliationReport{}, fmt.Errorf("read usage partition %s: %w", entry.Path, readErr)
		}
		if err := verifyRows(rows, entry, seen, canonicalRows); err != nil {
			return ReconciliationReport{}, fmt.Errorf("verify usage partition %s: %w", entry.Path, err)
		}
		if entry.MaxSequence > lastSequence {
			lastSequence = entry.MaxSequence
		}
		if firstRetainedSequence == 0 || entry.MinSequence < firstRetainedSequence {
			firstRetainedSequence = entry.MinSequence
		}
	}
	if lastSequence > manifest.LastSequence ||
		(len(manifest.Files) > 0 && lastSequence != manifest.LastSequence) {
		return ReconciliationReport{}, errors.New("usage manifest last sequence does not match its files")
	}
	report.ParquetRecords = int64(len(seen))
	if source == nil || firstRetainedSequence == 0 {
		return report, nil
	}

	// Count attempts during the content check. HistoryStore authenticates and
	// decodes each attempt it visits, so a separate count would repeat that work.
	if err := source.AttemptsAfter(firstRetainedSequence-1, func(attempt AttemptEvent) error {
		if attempt.Sequence > manifest.LastSequence {
			return errStopWalk
		}
		report.LedgerRecords++
		row, exists := canonicalRows[attempt.EventID]
		if !exists {
			return fmt.Errorf("usage reconciliation missing event %s", attempt.EventID)
		}
		if row.ProviderCacheWriteLongInputTokens != attempt.ProviderCacheWriteLongInputTokens ||
			row != narrowToSchema(toParquetAttempt(attempt), row.SchemaVersion) {
			return fmt.Errorf("usage reconciliation content mismatch for event %s", attempt.EventID)
		}
		return nil
	}); err != nil && !errors.Is(err, errStopWalk) {
		return ReconciliationReport{}, err
	}
	if report.LedgerRecords != report.ParquetRecords {
		return ReconciliationReport{}, fmt.Errorf("usage reconciliation mismatch: parquet=%d ledger=%d", report.ParquetRecords, report.LedgerRecords)
	}
	return report, nil
}

func (e *Exporter) PruneBefore(cutoff time.Time) (RetentionReport, error) {
	cutoffDate := cutoff.UTC().Format("2006-01-02")
	report := RetentionReport{Cutoff: cutoffDate}
	manifest, err := e.LoadManifest()
	if err != nil {
		return report, err
	}
	if !supportedManifestSchema(manifest.SchemaVersion) {
		return report, fmt.Errorf("usage manifest schema version %d is not supported", manifest.SchemaVersion)
	}
	// Recovery can append an older day after a newer one. Reconciliation
	// needs every attempt from the first retained sequence to LastSequence,
	// so only an expired prefix in ledger order can be dropped.
	manifest.sortBySequence()
	var high uint64
	cut := 0
	for i, entry := range manifest.Files {
		if entry.Date >= cutoffDate {
			break
		}
		// Older exports grouped a batch by date. Never cut between files
		// whose sequence ranges overlap, even if the first file has expired.
		high = max(high, entry.MaxSequence)
		if i+1 == len(manifest.Files) || high < manifest.Files[i+1].MinSequence {
			cut = i + 1
		}
	}
	if cut == 0 && len(manifest.PendingDeletes) == 0 {
		return report, nil
	}
	manifest.PendingDeletes = append(manifest.PendingDeletes, manifest.Files[:cut]...)
	manifest.Files = manifest.Files[cut:]
	// Only named partitions below the retained range can be removed. Files
	// outside the manifest may be awaiting adoption by a later export.
	var rows int64
	for _, entry := range manifest.PendingDeletes {
		if _, err := time.Parse("2006-01-02", entry.Date); err != nil ||
			entry.Path != entry.partitionPath() || entry.MinSequence == 0 ||
			entry.MinSequence > entry.MaxSequence || entry.MaxSequence > manifest.LastSequence ||
			(len(manifest.Files) != 0 && entry.MaxSequence >= manifest.Files[0].MinSequence) {
			return report, fmt.Errorf("invalid usage partition pending removal: %q", entry.Path)
		}
		if err := addInt64(&rows, entry.Records); err != nil {
			return report, err
		}
	}
	if cut > 0 {
		if err := e.commitManifest(manifest); err != nil {
			return report, fmt.Errorf("commit retained usage manifest: %w", err)
		}
	}
	for _, entry := range manifest.PendingDeletes {
		path, err := e.safeManifestPath(entry.Path)
		if err != nil {
			return report, err
		}
		partition := filepath.Dir(path)
		info, err := os.Lstat(partition)
		if errors.Is(err, os.ErrNotExist) {
			continue // A previous pass already removed this directory.
		}
		if err != nil {
			return report, err
		}
		if !info.IsDir() {
			return report, fmt.Errorf("invalid usage partition directory: %s", partition)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return report, fmt.Errorf("remove expired usage partition: %w", err)
		}
		if err := durable.SyncDirectory(partition); err != nil {
			return report, err
		}
		if err := os.Remove(partition); err != nil && !errors.Is(err, os.ErrNotExist) {
			// A non-empty partition can contain another retained file.
			if !isDirectoryNotEmpty(err) {
				return report, err
			}
		}
	}
	if err := durable.SyncDirectory(e.root); err != nil {
		return report, err
	}
	// Acknowledge and report the batch only after all unlinks are durable.
	count := len(manifest.PendingDeletes)
	manifest.PendingDeletes = nil
	if err := e.commitManifest(manifest); err != nil {
		return report, fmt.Errorf("commit completed usage removals: %w", err)
	}
	report.FilesRemoved, report.RowsRemoved = count, rows
	return report, nil
}

func (f ManifestFile) partitionPath() string {
	return fmt.Sprintf("date=%s/usage-%020d-%020d.%s", f.Date, f.MinSequence, f.MaxSequence, partitionExtension(f.format()))
}

func (e *Exporter) publishPartition(date string, attempts []AttemptEvent) (ManifestFile, error) {
	if len(attempts) == 0 {
		return ManifestFile{}, errors.New("cannot publish an empty usage partition")
	}
	rows := make([]parquetAttempt, len(attempts))
	entry := ManifestFile{
		SchemaVersion: parquetSchemaVersion, Date: date, MinSequence: attempts[0].Sequence,
		MaxSequence: attempts[len(attempts)-1].Sequence, Records: int64(len(attempts)),
		Format: e.format,
	}
	for index, attempt := range attempts {
		rows[index] = toParquetAttempt(attempt)
		if err := addInt64(&entry.InputTokens, attempt.ProviderInputTokens); err != nil {
			return ManifestFile{}, err
		}
		if err := addInt64(&entry.OutputTokens, attempt.ProviderOutputTokens); err != nil {
			return ManifestFile{}, err
		}
		if cost, ok := attempt.KnownCostMicrosUSD(); ok {
			if err := addInt64(&entry.CostMicrosUSD, cost); err != nil {
				return ManifestFile{}, err
			}
		}
	}
	entry.Path = entry.partitionPath()
	path := filepath.Join(e.root, filepath.FromSlash(entry.Path))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return ManifestFile{}, fmt.Errorf("create usage partition: %w", err)
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if e.format == FormatNDJSON {
			if err := writeNDJSONAtomic(path, rows); err != nil {
				return ManifestFile{}, err
			}
		} else if err := writeParquetAtomic(path, rows); err != nil {
			return ManifestFile{}, err
		}
	} else if err != nil {
		return ManifestFile{}, err
	} else {
		existing, err := readAttemptRows(path, e.format)
		if err != nil {
			return ManifestFile{}, fmt.Errorf("read orphan usage partition: %w", err)
		}
		version, ok := matchingOrphanSchema(existing, rows)
		if !ok {
			return ManifestFile{}, fmt.Errorf("existing usage partition conflicts with export: %s", entry.Path)
		}
		entry.SchemaVersion = version
	}
	checksum, err := fileSHA256(path)
	if err != nil {
		return ManifestFile{}, err
	}
	entry.SHA256 = checksum
	return entry, nil
}

func partitionExtension(format string) string {
	if format == FormatNDJSON {
		return "ndjson"
	}
	return "parquet"
}

func readAttemptRows(path, format string) ([]parquetAttempt, error) {
	if format == FormatNDJSON {
		return readNDJSONFile[parquetAttempt](path)
	}
	return parquet.ReadFile[parquetAttempt](path)
}

// writeNDJSONAtomic follows the exact durability sequence writeParquetAtomic
// already uses — temp file in the target directory, fsync, atomic rename,
// directory fsync. A partition's durability story does not depend on what
// container is inside it.
func writeNDJSONAtomic[T any](path string, rows []T) (err error) {
	temp, err := os.CreateTemp(filepath.Dir(path), ".ndjson-*.tmp")
	if err != nil {
		return fmt.Errorf("create usage ndjson temp file: %w", err)
	}
	tempPath := temp.Name()
	defer func() {
		temp.Close()
		if err != nil {
			_ = os.Remove(tempPath)
		}
	}()
	if err = temp.Chmod(0o600); err != nil {
		return err
	}
	encoder := json.NewEncoder(temp)
	for _, row := range rows {
		if err = encoder.Encode(row); err != nil {
			return fmt.Errorf("write usage ndjson: %w", err)
		}
	}
	if err = temp.Sync(); err != nil {
		return fmt.Errorf("sync usage ndjson: %w", err)
	}
	if err = temp.Close(); err != nil {
		return fmt.Errorf("close usage ndjson: %w", err)
	}
	if err = os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("publish usage ndjson: %w", err)
	}
	return durable.SyncDirectory(filepath.Dir(path))
}

func readNDJSONFile[T any](path string) ([]T, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var rows []T
	decoder := json.NewDecoder(file)
	for decoder.More() {
		var row T
		if err := decoder.Decode(&row); err != nil {
			return nil, fmt.Errorf("decode usage ndjson row: %w", err)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func writeParquetAtomic(path string, rows []parquetAttempt) (err error) {
	temp, err := os.CreateTemp(filepath.Dir(path), ".usage-*.parquet.tmp")
	if err != nil {
		return fmt.Errorf("create usage parquet temp file: %w", err)
	}
	tempPath := temp.Name()
	defer func() {
		temp.Close()
		if err != nil {
			_ = os.Remove(tempPath)
		}
	}()
	if err = temp.Chmod(0o600); err != nil {
		return err
	}
	// Explicit rather than the library's default, and zstd rather than snappy:
	// these columns are identifiers, enumerations and timestamps, which
	// dictionary-encode well and then compress well again, and a partition is
	// written once and read rarely. Existing partitions are never rewritten, so
	// this only changes what is written from here on — a reader handles both,
	// because the codec is recorded per column chunk in the file itself.
	writer := parquet.NewGenericWriter[parquetAttempt](temp, parquet.Compression(&zstd.Codec{}))
	if _, err = writer.Write(rows); err != nil {
		_ = writer.Close()
		return fmt.Errorf("write usage parquet: %w", err)
	}
	if err = writer.Close(); err != nil {
		return fmt.Errorf("close usage parquet writer: %w", err)
	}
	if err = temp.Sync(); err != nil {
		return fmt.Errorf("sync usage parquet: %w", err)
	}
	if err = temp.Close(); err != nil {
		return fmt.Errorf("close usage parquet: %w", err)
	}
	if err = os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("publish usage parquet: %w", err)
	}
	return durable.SyncDirectory(filepath.Dir(path))
}

func (e *Exporter) commitManifest(manifest Manifest) (err error) {
	if err := os.MkdirAll(e.root, 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(e.root, ".manifest-*.json.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer func() {
		temp.Close()
		if err != nil {
			_ = os.Remove(tempPath)
		}
	}()
	if err = temp.Chmod(0o600); err != nil {
		return err
	}
	encoder := json.NewEncoder(temp)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(manifest); err != nil {
		return err
	}
	if err = temp.Sync(); err != nil {
		return err
	}
	if err = temp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tempPath, filepath.Join(e.root, "manifest.json")); err != nil {
		return err
	}
	return durable.SyncDirectory(e.root)
}

func (e *Exporter) safeManifestPath(relative string) (string, error) {
	if relative == "" || filepath.IsAbs(relative) {
		return "", errors.New("usage manifest contains an invalid path")
	}
	clean := filepath.Clean(filepath.FromSlash(relative))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("usage manifest path escapes the usage directory")
	}
	path := filepath.Join(e.root, clean)
	if filepath.Dir(path) == e.root {
		return "", errors.New("usage parquet must be inside a date partition")
	}
	return path, nil
}

// narrowToSchema restates a freshly derived row as the given schema version
// would have written it, so it can be compared against a partition that is
// older than the current schema.
//
// Partitions are frozen once published. Reconciliation re-derives what a row
// should contain from the Ledger, which necessarily produces the current
// schema, so every column added after a partition was written would read as a
// content mismatch — the row on disk is not wrong, it is just older. Only
// columns the row's own schema could express take part in the comparison.
func narrowToSchema(row parquetAttempt, version int32) parquetAttempt {
	row.SchemaVersion = version
	if version < 11 {
		row.EstimatedInputTokens = 0
	}
	if version < 10 {
		row.EstimatedOutputTokens = 0
		row.VideoSeconds = 0
	}
	if version < 9 {
		row.ProviderCacheWriteLongInputTokens = 0
	}
	if version < 8 {
		row.AccountRegionID = ""
		row.ProviderFailureReason = ""
		row.Retryable = false
		row.Ambiguous = false
		row.FailureSemanticsRecorded = false
	}
	if version < 7 {
		// Schema 7 introduced the Provider Offering and Profile attribution.
		row.OfferingID = ""
		row.ProfileID = ""
	}
	if version < 6 {
		row.WorkUnitID = ""
		row.RunID = ""
	}
	if version < 5 {
		// Schema 5 introduced the upstream's own failure identifiers.
		row.ProviderCode = ""
		row.ProviderRequestID = ""
		row.FailurePhase = ""
	}
	if version < 4 {
		// Schema 4 introduced the provider token tiers.
		row.ProviderCachedInputTokens = 0
		row.ProviderCacheWriteInputTokens = 0
		row.ProviderReasoningTokens = 0
	}
	return row
}

func verifyRows(rows []parquetAttempt, entry ManifestFile, seen map[string]struct{}, canonical map[string]parquetAttempt) error {
	if int64(len(rows)) != entry.Records || len(rows) == 0 {
		return errors.New("record count mismatch")
	}
	var inputTokens, outputTokens, cost int64
	for _, row := range rows {
		// The readable range, not the current version. Partitions are never
		// rewritten, so a bump leaves every row already on disk at the older
		// version; demanding the current one here fails verification for
		// exactly the installs that have history. This is the same
		// exact-equality trap the manifest gate above documents, one level
		// further down.
		if !supportedManifestSchema(int(row.SchemaVersion)) || row.Sequence <= 0 || row.EventID == "" {
			return errors.New("invalid row")
		}
		if _, exists := seen[row.EventID]; exists {
			return fmt.Errorf("duplicate event ID %s", row.EventID)
		}
		seen[row.EventID] = struct{}{}
		if canonical != nil {
			canonical[row.EventID] = row
		}
		if err := addInt64(&inputTokens, row.ProviderInputTokens); err != nil {
			return err
		}
		if err := addInt64(&outputTokens, row.ProviderOutputTokens); err != nil {
			return err
		}
		if err := addInt64(&cost, row.CostMicrosUSD); err != nil {
			return err
		}
	}
	if uint64(rows[0].Sequence) != entry.MinSequence ||
		uint64(rows[len(rows)-1].Sequence) != entry.MaxSequence ||
		inputTokens != entry.InputTokens || outputTokens != entry.OutputTokens ||
		cost != entry.CostMicrosUSD {
		return errors.New("partition summary mismatch")
	}
	return nil
}

func toParquetAttempt(attempt AttemptEvent) parquetAttempt {
	cost, costKnown := attempt.KnownCostMicrosUSD()
	inputCost, outputCost, fixedCost := int64(0), int64(0), int64(0)
	if attempt.InputCostMicrosUSD != nil {
		inputCost = *attempt.InputCostMicrosUSD
	}
	if attempt.OutputCostMicrosUSD != nil {
		outputCost = *attempt.OutputCostMicrosUSD
	}
	if attempt.FixedCostMicrosUSD != nil {
		fixedCost = *attempt.FixedCostMicrosUSD
	}
	var snapshotJSON string
	if attempt.PriceSnapshot != nil {
		if encoded, err := json.Marshal(attempt.PriceSnapshot); err == nil {
			snapshotJSON = string(encoded)
		}
	}
	return parquetAttempt{
		SchemaVersion: parquetSchemaVersion, EventID: attempt.EventID,
		RequestID: attempt.RequestID, AttemptID: attempt.AttemptID,
		Sequence: int64(attempt.Sequence), AttemptNumber: int32(attempt.AttemptNumber),
		ProjectID: attempt.ProjectID, KeyID: attempt.KeyID, RouteID: attempt.RouteID,
		WorkUnitID: attempt.WorkUnitID, RunID: attempt.RunID,
		DeploymentID: attempt.DeploymentID,
		ProviderID:   attempt.ProviderID, RequestedModel: attempt.RequestedModel,
		OfferingID: string(attempt.OfferingID), ProfileID: string(attempt.ProfileID),
		AccountRegionID: string(attempt.AccountRegionID),
		ProviderModel:   attempt.ProviderModel, ProviderInputTokens: attempt.ProviderInputTokens,
		ProviderOutputTokens:              attempt.ProviderOutputTokens,
		ProviderCachedInputTokens:         attempt.ProviderCachedInputTokens,
		ProviderCacheWriteInputTokens:     attempt.ProviderCacheWriteInputTokens,
		ProviderCacheWriteLongInputTokens: attempt.ProviderCacheWriteLongInputTokens,
		ProviderReasoningTokens:           attempt.ProviderReasoningTokens,
		PreparedOutputTokens:              attempt.PreparedOutputTokens,
		CostMicrosUSD:                     cost, CostKnown: costKnown,
		PriceEvidenceStatus: string(attempt.PriceEvidenceStatus), CostValueStatus: string(attempt.CostValueStatus),
		BillingMode: func() string {
			if attempt.PriceSnapshot != nil {
				return string(attempt.PriceSnapshot.BillingMode)
			}
			return ""
		}(),
		PriceSnapshotJSON: snapshotJSON, InputCostMicrosUSD: inputCost, OutputCostMicrosUSD: outputCost, FixedCostMicrosUSD: fixedCost,
		TokenUsageSource: string(attempt.TokenUsageSource), CostEstimated: attempt.CostEstimated,
		TokensEstimated: attempt.TokensEstimated, EstimatedInputTokens: attempt.EstimatedInputTokens, EstimatedOutputTokens: attempt.EstimatedOutputTokens, VideoSeconds: attempt.VideoSeconds,
		StartedAtMicros:   attempt.StartedAt.UTC().UnixMicro(),
		CompletedAtMicros: attempt.CompletedAt.UTC().UnixMicro(),
		Status:            attempt.Status, ErrorClass: attempt.ErrorClass,
		HTTPStatus:               int32(attempt.HTTPStatus),
		ProviderCode:             attempt.ProviderCode,
		ProviderFailureReason:    string(attempt.ProviderFailureReason),
		ProviderRequestID:        attempt.ProviderRequestID,
		FailurePhase:             attempt.FailurePhase,
		Retryable:                attempt.Retryable,
		Ambiguous:                attempt.Ambiguous,
		FailureSemanticsRecorded: attempt.FailureSemanticsRecorded,
		LatencyMillis:            attempt.LatencyMillis,
		RetryCount:               int32(attempt.RetryCount), FallbackCount: int32(attempt.FallbackCount),
	}
}

// matchingOrphanSchema allows export to adopt an older file published before
// its manifest commit. Compare every value, including zero defaults for missing
// columns, so adoption cannot discard usage facts present in the Ledger.
func matchingOrphanSchema(existing, expected []parquetAttempt) (int, bool) {
	if len(existing) == 0 || len(existing) != len(expected) {
		return 0, false
	}
	version := existing[0].SchemaVersion
	if !supportedManifestSchema(int(version)) {
		return 0, false
	}
	for i, row := range expected {
		row.SchemaVersion = version
		if existing[i] != row {
			return 0, false
		}
	}
	return int(version), true
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func isDirectoryNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}
