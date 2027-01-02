package backup

import (
	"archive/tar"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/akz142857/Halro/internal/buildinfo"
	"github.com/akz142857/Halro/internal/durable"
	"github.com/akz142857/Halro/internal/ledger"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
)

const manifestVersion = 5
const maxManifestBytes = 1 << 20

type LocalCustody struct {
	Mode             string `json:"mode"`
	Kind             string `json:"kind"`
	InstanceID       string `json:"instance_id"`
	KeyVersion       uint64 `json:"key_version"`
	Generation       uint64 `json:"wrapping_generation"`
	Revision         uint64 `json:"descriptor_revision"`
	PrimaryRevision  uint64 `json:"primary_revision"`
	RecoveryRevision uint64 `json:"recovery_revision"`
}

func (m Manifest) checkLocal() error {
	l := m.Local
	if m.FormatVersion != 5 {
		if l != nil || m.Metadata.SchemaVersion == boltstore.LocalSchemaVersion {
			return errors.New("Local custody requires standalone backup v5")
		}
		return nil
	}
	if m.RestoreDrillVerified || l == nil || l.Mode != "local" || l.Kind != "standalone" || l.InstanceID == "" || l.KeyVersion == 0 || l.Generation == 0 || l.Revision == 0 || l.PrimaryRevision == 0 || l.RecoveryRevision == 0 ||
		m.Metadata.SchemaVersion != boltstore.LocalSchemaVersion || m.Metadata.MetadataJournalEpoch == 0 || !validSHA256(m.KeySlotDescriptorSHA256) ||
		m.ClusterID != "" || m.ClusterIncarnation != "" || m.SourceNodeID != "" || m.SourceRole != "" || m.Term != 0 || m.AppliedIndex != 0 || m.PerStoreHead != nil || m.MetadataJournalEpoch != 0 || m.MetadataJournalSequence != 0 {
		return errors.New("invalid standalone Local backup manifest")
	}
	// A Local restore publishes the extracted data tree as a unit. Only
	// import the payload families written by the standalone v5 writer.
	hasUsage := false
	for _, f := range m.Files {
		switch f.Path {
		case "config/config.yaml", "data/metadata.db", "data/metadata.journal",
			"data/governance/governance.journal", "data/audit/audit.log",
			"data/ledger/ledger.wal", "data/ledger/segments.json":
		case "data/usage/manifest.json":
			hasUsage = true
		default:
			if (strings.HasPrefix(f.Path, "data/usage/") && m.UsageManifestVersion > 0) || path.Dir(f.Path) == "data/provider-objects" {
				continue
			}
			if strings.HasPrefix(f.Path, "data/ledger/ledger-") && path.Dir(f.Path) == "data/ledger" && (strings.HasSuffix(f.Path, ".wal") || strings.HasSuffix(f.Path, ".seg.gz")) {
				continue
			}
			return errors.New("unexpected standalone Local backup entry")
		}
	}
	if m.UsageManifestVersion < 0 || hasUsage != (m.UsageManifestVersion > 0) {
		return errors.New("inconsistent Local usage manifest")
	}
	return nil
}

type SourceFile struct {
	ArchivePath string
	LocalPath   string
}

type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type StoreHead struct {
	Generation uint64 `json:"generation"`
	Sequence   uint64 `json:"sequence"`
}

type Manifest struct {
	Local                      *LocalCustody          `json:"local_custody,omitempty"`
	FormatVersion              int                    `json:"format_version"`
	BackupID                   string                 `json:"backup_id"`
	CreatedAt                  time.Time              `json:"created_at"`
	Encrypted                  bool                   `json:"encrypted"`
	Metadata                   boltstore.MetadataInfo `json:"metadata"`
	LedgerWatermark            ledger.Watermark       `json:"ledger_watermark"`
	UsageManifestVersion       int                    `json:"usage_manifest_version"`
	LedgerFeatureEpoch         uint8                  `json:"ledger_feature_epoch,omitempty"`
	MinimumLedgerReaderVersion string                 `json:"minimum_ledger_reader_version,omitempty"`
	// LedgerChainHead is the epoch-4 chain head (ADR 0016) as of the moment
	// this backup's Ledger snapshot was taken. LedgerChainVerified is false
	// when the source Ledger had not yet written any epoch-4 frame — a chain
	// head of all zeros in that case is "nothing to verify yet", not a
	// tampered or empty chain, and restore must not confuse the two.
	LedgerChainHeadSequence uint64               `json:"ledger_chain_head_sequence,omitempty"`
	LedgerChainHeadOffset   int64                `json:"ledger_chain_head_offset,omitempty"`
	LedgerChainHeadHash     [32]byte             `json:"ledger_chain_head_hash,omitempty"`
	LedgerChainVerified     bool                 `json:"ledger_chain_verified,omitempty"`
	GovernanceSequence      uint64               `json:"governance_sequence,omitempty"`
	GovernanceOffset        int64                `json:"governance_offset,omitempty"`
	GovernanceHeadHash      [32]byte             `json:"governance_head_hash,omitempty"`
	GovernanceFormatVersion int                  `json:"governance_format_version,omitempty"`
	PricingStateSHA256      string               `json:"pricing_state_sha256,omitempty"`
	PendingIntentSHA256     string               `json:"pending_intent_sha256,omitempty"`
	PendingIntents          int                  `json:"pending_intents,omitempty"`
	MasterKeyFingerprint    string               `json:"master_key_fingerprint"`
	KeySlotDescriptorSHA256 string               `json:"key_slot_descriptor_sha256,omitempty"`
	RestoreDrillVerified    bool                 `json:"restore_drill_verified"`
	Build                   buildinfo.Info       `json:"build"`
	ClusterID               string               `json:"cluster_id,omitempty"`
	ClusterIncarnation      string               `json:"cluster_incarnation,omitempty"`
	SourceNodeID            string               `json:"source_node_id,omitempty"`
	SourceRole              string               `json:"source_role,omitempty"`
	Term                    uint64               `json:"term,omitempty"`
	AppliedIndex            uint64               `json:"applied_index,omitempty"`
	MetadataJournalEpoch    uint64               `json:"metadata_journal_epoch,omitempty"`
	MetadataJournalSequence uint64               `json:"metadata_journal_sequence,omitempty"`
	PerStoreHead            map[string]StoreHead `json:"per_store_head,omitempty"`
	Files                   []File               `json:"files"`
}

type CreateOptions struct {
	Local                      *LocalCustody
	OutputPath                 string
	BackupKey                  []byte
	Files                      []SourceFile
	Metadata                   boltstore.MetadataInfo
	LedgerWatermark            ledger.Watermark
	UsageManifestVersion       int
	LedgerFeatureEpoch         uint8
	MinimumLedgerReaderVersion string
	LedgerChainHeadSequence    uint64
	LedgerChainHeadOffset      int64
	LedgerChainHeadHash        [32]byte
	LedgerChainVerified        bool
	GovernanceSequence         uint64
	GovernanceOffset           int64
	GovernanceHeadHash         [32]byte
	GovernanceFormatVersion    int
	PricingStateSHA256         string
	PendingIntentSHA256        string
	PendingIntents             int
	MasterKeyFingerprint       string
	KeySlotDescriptorSHA256    string
	ClusterID                  string
	ClusterIncarnation         string
	SourceNodeID               string
	SourceRole                 string
	Term                       uint64
	AppliedIndex               uint64
	MetadataJournalEpoch       uint64
	MetadataJournalSequence    uint64
	PerStoreHead               map[string]StoreHead
	Build                      buildinfo.Info
	Now                        func() time.Time
}

func Create(options CreateOptions) (Manifest, error) {
	if !filepath.IsAbs(options.OutputPath) {
		return Manifest{}, errors.New("backup output path must be absolute")
	}
	if len(options.BackupKey) != 32 {
		return Manifest{}, errors.New("backup key must be exactly 32 bytes")
	}
	if len(options.Files) == 0 {
		return Manifest{}, errors.New("backup files are required")
	}
	if options.ClusterID != "" {
		if options.ClusterIncarnation == "" || options.SourceNodeID == "" || options.SourceRole != "replica" ||
			options.Term == 0 || len(options.PerStoreHead) != 4 {
			return Manifest{}, errors.New("Replica backup cluster metadata is incomplete")
		}
		metadataHead, ok := options.PerStoreHead["metadata"]
		if !ok || metadataHead.Generation != options.MetadataJournalEpoch || metadataHead.Sequence != options.MetadataJournalSequence {
			return Manifest{}, errors.New("Replica backup metadata journal head is inconsistent")
		}
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if _, err := os.Lstat(options.OutputPath); err == nil {
		return Manifest{}, errors.New("backup output already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return Manifest{}, err
	}
	if err := os.MkdirAll(filepath.Dir(options.OutputPath), 0o700); err != nil {
		return Manifest{}, err
	}
	files := slices.Clone(options.Files)
	slices.SortFunc(files, func(left, right SourceFile) int {
		return strings.Compare(left.ArchivePath, right.ArchivePath)
	})
	seen := make(map[string]struct{}, len(files))
	for index := range files {
		clean, err := safeArchivePath(files[index].ArchivePath)
		if err != nil {
			return Manifest{}, err
		}
		files[index].ArchivePath = clean
		if _, exists := seen[clean]; exists || clean == "manifest.json" {
			return Manifest{}, fmt.Errorf("duplicate or reserved backup path %q", clean)
		}
		seen[clean] = struct{}{}
	}
	backupID, err := randomID()
	if err != nil {
		return Manifest{}, err
	}
	formatVersion := 2
	if options.GovernanceFormatVersion > 0 {
		formatVersion = 3
	}
	if options.ClusterID != "" {
		formatVersion = 4
	}
	if options.Local != nil {
		formatVersion = 5
	}
	manifest := Manifest{
		Local:         options.Local,
		FormatVersion: formatVersion, BackupID: backupID,
		CreatedAt: options.Now().UTC(), Encrypted: true,
		Metadata: options.Metadata, LedgerWatermark: options.LedgerWatermark,
		UsageManifestVersion: options.UsageManifestVersion,
		LedgerFeatureEpoch:   options.LedgerFeatureEpoch, MinimumLedgerReaderVersion: options.MinimumLedgerReaderVersion,
		LedgerChainHeadSequence: options.LedgerChainHeadSequence, LedgerChainHeadOffset: options.LedgerChainHeadOffset,
		LedgerChainHeadHash: options.LedgerChainHeadHash, LedgerChainVerified: options.LedgerChainVerified,
		GovernanceSequence: options.GovernanceSequence, GovernanceOffset: options.GovernanceOffset,
		GovernanceHeadHash: options.GovernanceHeadHash, GovernanceFormatVersion: options.GovernanceFormatVersion,
		PricingStateSHA256: options.PricingStateSHA256, PendingIntentSHA256: options.PendingIntentSHA256, PendingIntents: options.PendingIntents,
		MasterKeyFingerprint:    options.MasterKeyFingerprint,
		KeySlotDescriptorSHA256: options.KeySlotDescriptorSHA256,
		RestoreDrillVerified:    false,
		Build:                   options.Build,
		ClusterID:               options.ClusterID, ClusterIncarnation: options.ClusterIncarnation,
		SourceNodeID: options.SourceNodeID, SourceRole: options.SourceRole,
		Term: options.Term, AppliedIndex: options.AppliedIndex,
		MetadataJournalEpoch: options.MetadataJournalEpoch, MetadataJournalSequence: options.MetadataJournalSequence,
		PerStoreHead: options.PerStoreHead,
	}
	if manifest.FormatVersion != 5 {
		if err := manifest.checkLocal(); err != nil {
			return Manifest{}, err
		}
	}
	temp, err := os.CreateTemp(filepath.Dir(options.OutputPath), ".halro-backup-*.tmp")
	if err != nil {
		return Manifest{}, err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return Manifest{}, err
	}
	encrypted, err := newEncryptWriter(temp, options.BackupKey)
	if err != nil {
		temp.Close()
		return Manifest{}, err
	}
	archive := tar.NewWriter(encrypted)
	for _, source := range files {
		entry, err := writeSource(archive, source)
		if err != nil {
			archive.Close()
			encrypted.Close()
			temp.Close()
			return Manifest{}, err
		}
		manifest.Files = append(manifest.Files, entry)
	}
	if manifest.FormatVersion == 5 {
		if err := manifest.validateFormat(); err != nil {
			archive.Close()
			encrypted.Close()
			temp.Close()
			return Manifest{}, err
		}
	}
	encodedManifest, err := json.Marshal(manifest)
	if err == nil && len(encodedManifest) > maxManifestBytes {
		err = errors.New("backup manifest exceeds size limit")
	}
	if err == nil {
		err = archive.WriteHeader(&tar.Header{
			Name: "manifest.json", Mode: 0o600, Size: int64(len(encodedManifest)),
			ModTime: manifest.CreatedAt, Typeflag: tar.TypeReg,
		})
	}
	if err == nil {
		_, err = archive.Write(encodedManifest)
	}
	if closeErr := archive.Close(); err == nil {
		err = closeErr
	}
	if closeErr := encrypted.Close(); err == nil {
		err = closeErr
	}
	if syncErr := temp.Sync(); err == nil {
		err = syncErr
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return Manifest{}, err
	}
	// Hard-link publication is atomic and, unlike Rename, cannot overwrite an
	// output created by a racing process after the initial existence check.
	if err := os.Link(tempPath, options.OutputPath); err != nil {
		return Manifest{}, err
	}
	if err := os.Remove(tempPath); err != nil {
		return Manifest{}, err
	}
	if err := durable.SyncDirectory(filepath.Dir(options.OutputPath)); err != nil {
		removeErr := os.Remove(options.OutputPath)
		cleanupSyncErr := durable.SyncDirectory(filepath.Dir(options.OutputPath))
		return Manifest{}, errors.Join(err, removeErr, cleanupSyncErr)
	}
	return manifest, nil
}

func Verify(archivePath string, backupKey []byte) (Manifest, error) {
	input, err := os.Open(archivePath)
	if err != nil {
		return Manifest{}, err
	}
	defer input.Close()
	decrypted, err := newDecryptReader(input, backupKey)
	if err != nil {
		return Manifest{}, err
	}
	reader := tar.NewReader(decrypted)
	observed := make(map[string]File)
	var manifest Manifest
	foundManifest := false
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Manifest{}, fmt.Errorf("read backup archive: %w", err)
		}
		if foundManifest {
			return Manifest{}, errors.New("backup contains entries after manifest")
		}
		name, err := safeArchivePath(header.Name)
		if err != nil || header.Typeflag != tar.TypeReg || header.Size < 0 {
			return Manifest{}, errors.New("backup contains an unsafe archive entry")
		}
		if name == "manifest.json" {
			if header.Size > maxManifestBytes {
				return Manifest{}, errors.New("backup manifest exceeds size limit")
			}
			payload, err := io.ReadAll(io.LimitReader(reader, header.Size+1))
			if err != nil || int64(len(payload)) != header.Size {
				return Manifest{}, errors.New("read backup manifest")
			}
			if err := json.Unmarshal(payload, &manifest); err != nil {
				return Manifest{}, fmt.Errorf("decode backup manifest: %w", err)
			}
			foundManifest = true
			continue
		}
		if _, duplicate := observed[name]; duplicate {
			return Manifest{}, fmt.Errorf("duplicate backup entry %q", name)
		}
		hash := sha256.New()
		count, err := io.Copy(hash, reader)
		if err != nil || count != header.Size {
			return Manifest{}, fmt.Errorf("read backup entry %q", name)
		}
		observed[name] = File{
			Path: name, Size: count, SHA256: hex.EncodeToString(hash.Sum(nil)),
		}
	}
	if _, err := io.Copy(io.Discard, decrypted); err != nil {
		return Manifest{}, fmt.Errorf("verify authenticated backup ending: %w", err)
	}
	if !foundManifest {
		return Manifest{}, errors.New("backup manifest is missing")
	}
	if err := manifest.validateFormat(); err != nil {
		return Manifest{}, err
	}
	if len(observed) != len(manifest.Files) {
		return Manifest{}, errors.New("backup file set does not match manifest")
	}
	for _, expected := range manifest.Files {
		actual, exists := observed[expected.Path]
		if !exists || actual != expected {
			return Manifest{}, fmt.Errorf("backup checksum mismatch for %q", expected.Path)
		}
		delete(observed, expected.Path)
	}
	if len(observed) != 0 {
		return Manifest{}, errors.New("backup contains unmanifested files")
	}
	return manifest, nil
}

// Validate the same format contract on v5 creation and on verification.
func (manifest Manifest) validateFormat() error {
	if err := manifest.checkLocal(); err != nil {
		return err
	}
	if manifest.FormatVersion != 5 && manifest.Metadata.SchemaVersion > boltstore.CurrentSchemaVersion() {
		return fmt.Errorf(
			"backup metadata schema version %d is newer than this Halro binary supports (schema version %d)",
			manifest.Metadata.SchemaVersion, boltstore.CurrentSchemaVersion(),
		)
	}
	if (manifest.FormatVersion < 1 || manifest.FormatVersion > manifestVersion) || !manifest.Encrypted ||
		manifest.BackupID == "" || manifest.CreatedAt.IsZero() ||
		manifest.Metadata.SchemaVersion == 0 ||
		manifest.Metadata.TxID == 0 ||
		!validFingerprint(manifest.MasterKeyFingerprint) {
		return errors.New("backup manifest is invalid")
	}
	if manifest.FormatVersion >= 2 && (manifest.LedgerFeatureEpoch < 4 ||
		manifest.MinimumLedgerReaderVersion != fmt.Sprintf("v%d", manifest.LedgerFeatureEpoch) ||
		!validSHA256Label(manifest.PricingStateSHA256) || !validSHA256Label(manifest.PendingIntentSHA256)) {
		return errors.New("backup compatibility manifest is invalid")
	}
	if manifest.FormatVersion >= 3 && (manifest.GovernanceFormatVersion != 1 || manifest.GovernanceOffset < 0) {
		return errors.New("backup Governance manifest is invalid")
	}
	if manifest.FormatVersion == 4 {
		metadataHead, metadataOK := manifest.PerStoreHead["metadata"]
		if manifest.ClusterID == "" || manifest.ClusterIncarnation == "" || manifest.SourceNodeID == "" ||
			manifest.SourceRole != "replica" || manifest.Term == 0 || len(manifest.PerStoreHead) != 4 ||
			!metadataOK || metadataHead.Generation != manifest.MetadataJournalEpoch || metadataHead.Sequence != manifest.MetadataJournalSequence {
			return errors.New("backup Replica prefix manifest is invalid")
		}
		for _, name := range []string{"ledger", "audit", "governance", "metadata"} {
			if _, ok := manifest.PerStoreHead[name]; !ok {
				return errors.New("backup Replica per-store head set is incomplete")
			}
		}
	}
	if manifest.LedgerChainVerified && (manifest.LedgerChainHeadSequence > manifest.LedgerWatermark.Sequence ||
		manifest.LedgerChainHeadOffset > manifest.LedgerWatermark.Offset) {
		return errors.New("backup manifest ledger chain head is inconsistent with the ledger watermark")
	}
	if manifest.KeySlotDescriptorSHA256 != "" && !validSHA256(manifest.KeySlotDescriptorSHA256) {
		return errors.New("backup manifest Key Slot descriptor digest is invalid")
	}
	for _, required := range []string{
		"config/config.yaml", "data/metadata.db",
		"data/ledger/ledger.wal", "data/audit/audit.log",
	} {
		if _, exists := expectedFile(manifest.Files, required); !exists {
			return fmt.Errorf("backup is missing required file %q", required)
		}
	}
	if manifest.FormatVersion >= 3 {
		if _, exists := expectedFile(manifest.Files, "data/governance/governance.journal"); !exists {
			return errors.New("backup is missing Governance Journal")
		}
	}
	if manifest.FormatVersion == 4 {
		for _, required := range []string{"data/cluster/state.json", "data/cluster/ordering.journal", "data/metadata.journal"} {
			if _, exists := expectedFile(manifest.Files, required); !exists {
				return fmt.Errorf("Replica backup is missing required file %q", required)
			}
		}
	}
	if manifest.FormatVersion == 5 {
		if _, ok := expectedFile(manifest.Files, "data/metadata.journal"); !ok {
			return errors.New("Local backup is missing metadata journal")
		}
	}
	return nil
}

func validSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func validSHA256Label(value string) bool {
	return strings.HasPrefix(value, "sha256:") && validSHA256(strings.TrimPrefix(value, "sha256:"))
}

// Extract verifies the complete authenticated archive before writing regular
// files into an empty staging directory. Callers must validate staged domain
// data before publishing it as the live data directory.
func Extract(archivePath string, backupKey []byte, destination string) (Manifest, error) {
	manifest, err := Verify(archivePath, backupKey)
	if err != nil {
		return Manifest{}, err
	}
	if !filepath.IsAbs(destination) {
		return Manifest{}, errors.New("backup extraction destination must be absolute")
	}
	if entries, err := os.ReadDir(destination); err == nil && len(entries) != 0 {
		return Manifest{}, errors.New("backup extraction destination must be empty")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Manifest{}, err
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return Manifest{}, err
	}
	input, err := os.Open(archivePath)
	if err != nil {
		return Manifest{}, err
	}
	defer input.Close()
	decrypted, err := newDecryptReader(input, backupKey)
	if err != nil {
		return Manifest{}, err
	}
	reader := tar.NewReader(decrypted)
	extracted := make(map[string]struct{}, len(manifest.Files))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Manifest{}, fmt.Errorf("read backup archive: %w", err)
		}
		name, pathErr := safeArchivePath(header.Name)
		if pathErr != nil || header.Typeflag != tar.TypeReg || header.Size < 0 {
			return Manifest{}, errors.New("backup contains an unsafe archive entry")
		}
		if name == "manifest.json" {
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return Manifest{}, err
			}
			continue
		}
		expected, exists := expectedFile(manifest.Files, name)
		if !exists {
			return Manifest{}, fmt.Errorf("backup contains unmanifested file %q", name)
		}
		if _, duplicate := extracted[name]; duplicate {
			return Manifest{}, fmt.Errorf("duplicate backup entry %q", name)
		}
		localPath := filepath.Join(destination, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(localPath), 0o700); err != nil {
			return Manifest{}, err
		}
		output, err := os.OpenFile(localPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return Manifest{}, err
		}
		hash := sha256.New()
		count, copyErr := io.Copy(io.MultiWriter(output, hash), reader)
		syncErr := output.Sync()
		closeErr := output.Close()
		if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
			return Manifest{}, err
		}
		actualHash := hex.EncodeToString(hash.Sum(nil))
		if count != expected.Size || actualHash != expected.SHA256 {
			return Manifest{}, fmt.Errorf("backup checksum mismatch for %q", name)
		}
		extracted[name] = struct{}{}
	}
	if _, err := io.Copy(io.Discard, decrypted); err != nil {
		return Manifest{}, fmt.Errorf("verify authenticated backup ending: %w", err)
	}
	if len(extracted) != len(manifest.Files) {
		return Manifest{}, errors.New("extracted backup file set does not match manifest")
	}
	return manifest, durable.SyncDirectory(destination)
}

func validFingerprint(value string) bool {
	const prefix = "sha256:"
	if !strings.HasPrefix(value, prefix) || len(value) != len(prefix)+sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, prefix))
	return err == nil
}

func expectedFile(files []File, name string) (File, bool) {
	for _, file := range files {
		if file.Path == name {
			return file, true
		}
	}
	return File{}, false
}

func writeSource(archive *tar.Writer, source SourceFile) (File, error) {
	info, err := os.Lstat(source.LocalPath)
	if err != nil {
		return File{}, err
	}
	if !info.Mode().IsRegular() {
		return File{}, fmt.Errorf("backup source %q is not a regular file", source.LocalPath)
	}
	if hasMultipleLinks(info) {
		return File{}, fmt.Errorf("backup source %q has multiple hard links", source.LocalPath)
	}
	input, err := os.Open(source.LocalPath)
	if err != nil {
		return File{}, err
	}
	defer input.Close()
	header := &tar.Header{
		Name: source.ArchivePath, Mode: 0o600, Size: info.Size(),
		ModTime: info.ModTime().UTC(), Typeflag: tar.TypeReg,
	}
	if err := archive.WriteHeader(header); err != nil {
		return File{}, err
	}
	hash := sha256.New()
	count, err := io.Copy(io.MultiWriter(archive, hash), input)
	if err != nil || count != info.Size() {
		return File{}, fmt.Errorf("copy backup source %q", source.LocalPath)
	}
	return File{
		Path: source.ArchivePath, Size: count,
		SHA256: hex.EncodeToString(hash.Sum(nil)),
	}, nil
}

func safeArchivePath(value string) (string, error) {
	if value == "" || strings.ContainsRune(value, '\\') || path.IsAbs(value) {
		return "", errors.New("backup archive path is unsafe")
	}
	clean := path.Clean(value)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != value {
		return "", errors.New("backup archive path is unsafe")
	}
	return clean, nil
}

func randomID() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return "bkp_" + hex.EncodeToString(random[:]), nil
}
