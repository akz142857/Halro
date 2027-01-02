package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"time"

	"github.com/akz142857/Halro/internal/backup"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/masterkey"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
)

// Snapshot the exact YAML we validated. The CLI loaded its configuration
// before taking the instance lock, and a deployment may since have replaced
// the mounted file. Never feed an unchecked path to the archive writer.
func snapshotLocalBackupConfig(cfg config.Config, source, staging string) (string, error) {
	f, err := os.OpenFile(source, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", errors.New("cannot open Local backup configuration")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return "", errors.New("expected a regular Local configuration file without hard links")
	}
	raw, err := io.ReadAll(f)
	defer clear(raw)
	if err != nil {
		return "", err
	}
	loaded, err := config.Decode(bytes.NewReader(raw))
	if err != nil || loaded.Normalize() != nil || !reflect.DeepEqual(loaded, cfg) {
		return "", errors.New("Local configuration changed or does not match the instance: check --config and retry")
	}
	snapshot := filepath.Join(staging, "config.yaml")
	return snapshot, os.WriteFile(snapshot, raw, 0600)
}

func verifyLocalBackupKey(ctx context.Context, s *boltstore.Store, key []byte) error {
	info, err := localBackupIdentity(ctx, s)
	if err != nil {
		return err
	}
	d, err := s.KeySlotDescriptor(ctx)
	if err != nil {
		return err
	}
	if keyFingerprint(key) == d.MasterKeyFingerprint {
		return errors.New("backup key cannot be the DEK")
	}
	binding := masterkey.LocalBinding{InstanceID: info.InstanceID, KeyVersion: info.KeyVersion, Generation: info.Generation}
	return binding.CheckBackupKey(d, key)
}

func localBackupIdentity(ctx context.Context, s *boltstore.Store) (*backup.LocalCustody, error) {
	d, err := s.KeySlotDescriptor(ctx)
	if err != nil {
		return nil, err
	}
	p, err := masterkey.LocalSlot(d, masterkey.KeySlotPrimary)
	if err != nil {
		return nil, err
	}
	r, err := masterkey.LocalSlot(d, masterkey.KeySlotRecovery)
	if err != nil {
		return nil, err
	}
	k, err := s.VaultKeyring()
	if err != nil {
		return nil, err
	}
	instance, err := s.CustodyInstanceID()
	if err != nil {
		return nil, err
	}
	return &backup.LocalCustody{Mode: "local", Kind: "standalone", InstanceID: instance, KeyVersion: k.ActiveKeyVersion, Generation: d.ActiveGeneration, Revision: d.Revision, PrimaryRevision: p.Revision, RecoveryRevision: r.Revision}, nil
}

func restoreLocalArchive(ctx context.Context, cfg config.Config, m backup.Manifest, path string, key []byte, options RestoreOptions) (RestoreResult, error) {
	if m.FormatVersion != 5 || m.Local == nil || cfg.Storage.MasterKey.Mode != config.MasterKeyModeLocal || cfg.Replication != nil || options.UseRecoverySlot || options.ConfirmRecoverySlot != "" || options.NewIncarnation != "" {
		return RestoreResult{}, errors.New("a Local v5 archive requires standalone Local storage and cannot use HA or KMS options")
	}
	// In-place restore exchanges the whole directory. Keep both inputs
	// available under their original names even if the process exits just
	// after publication and the operator must repeat the command.
	for _, input := range []string{path, options.ConfigPath} {
		if input == "" {
			continue
		}
		real, err := filepath.EvalSymlinks(input)
		if err != nil || keypath.Outside(input, cfg.Storage.DataDir) != nil || keypath.Outside(real, cfg.Storage.DataDir) != nil {
			return RestoreResult{}, errors.New("keep the Local archive and target configuration outside the destination data directory")
		}
	}
	j := localJob{dst: cfg, target: options.ConfigPath, kind: localRestore, id: options.OperationID, recovery: options.RecoveryKeyFile, archive: &localArchive{m, key, path}}
	if j.recovery != "" {
		j.kind = localRestoreRescue
	} else if j.id == "" {
		j.id = "restore-" + m.BackupID
	}
	out, err := j.run(ctx)
	if err != nil {
		return RestoreResult{}, err
	}
	if out.Restore == nil {
		return RestoreResult{}, errors.New("missing Local restore receipt")
	}
	return *out.Restore, nil
}

func (j *localJob) checkSpace(ctx context.Context, populated bool) error {
	var size uint64
	if populated {
		n, _, err := migrationSpace(ctx, j.dst.Storage.DataDir)
		if err != nil {
			return err
		}
		size = n
	}
	if j.archive != nil {
		size = 0
		for _, file := range j.archive.manifest.Files {
			if file.Size < 0 || uint64(file.Size) > math.MaxUint64-size {
				return errors.New("invalid archive file size")
			}
			size += uint64(file.Size)
		}
	}
	var stats syscall.Statfs_t
	if err := syscall.Statfs(filepath.Dir(j.dst.Storage.DataDir), &stats); err != nil {
		return err
	}
	if size > uint64(stats.Bavail)*uint64(stats.Bsize) {
		return errors.New("insufficient candidate space")
	}
	return nil
}

// The archived config is evidence only. Resolve both keys solely from
// operator input and compare the original descriptor before any rebinding.
func (j *localJob) extractLocal(ctx context.Context, cfg config.Config) error {
	a := j.archive
	root, err := os.MkdirTemp(filepath.Dir(cfg.Storage.DataDir), ".halro-local-extract-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	m, err := backup.Extract(a.path, a.key, filepath.Join(root, "extract"))
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(m, a.manifest) {
		return errors.New("archive changed during restore")
	}
	data := filepath.Join(root, "extract", "data")
	files, err := os.ReadDir(data)
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := os.Rename(filepath.Join(data, file.Name()), filepath.Join(cfg.Storage.DataDir, file.Name())); err != nil {
			return err
		}
	}
	archived := filepath.Join(cfg.Storage.DataDir, "metadata.db")
	if archived != cfg.MetadataPath() {
		if _, err := os.Lstat(cfg.MetadataPath()); !os.IsNotExist(err) {
			return errors.New("target metadata name collides with archive contents")
		}
		if err := os.Rename(archived, cfg.MetadataPath()); err != nil {
			return err
		}
	}
	if err := j.checkArchiveSource(ctx, cfg); err != nil {
		return err
	}
	purpose := masterkey.KeySlotPrimary
	if j.kind == localRestoreRescue {
		purpose = masterkey.KeySlotRecovery
		cfg.Storage.MasterKey.Local = &config.LocalMasterKey{PrimaryFile: j.recovery}
	}
	return validateRestoreStage(ctx, cfg, cfg.Storage.DataDir, m, purpose, nil)
}

func (j *localJob) checkArchiveSource(ctx context.Context, cfg config.Config) error {
	s, err := boltstore.OpenLocal(cfg.MetadataPath(), true)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := verifyLocalBackupKey(ctx, s, j.archive.key); err != nil {
		return err
	}
	identity, err := localBackupIdentity(ctx, s)
	if err != nil || *identity != *j.archive.manifest.Local {
		return errors.New("archived custody identity mismatch")
	}
	d, err := s.KeySlotDescriptor(ctx)
	if err != nil {
		return err
	}
	digest, err := digestJSON(d)
	if err != nil || digest != j.archive.manifest.KeySlotDescriptorSHA256 {
		return errors.New("archived descriptor digest mismatch")
	}
	key, _, err := j.sourceKey(ctx, s)
	if err != nil {
		return err
	}
	defer clear(key)
	if keyFingerprint(key) != j.archive.manifest.MasterKeyFingerprint {
		return errors.New("archive key generation mismatch")
	}
	info, err := s.Info()
	if err != nil || info != j.archive.manifest.Metadata {
		return errors.New("archived metadata snapshot or journal position mismatch")
	}
	return verifyCustodySnapshot(ctx, cfg, s, key)
}

func (j *localJob) restoreState(ctx context.Context, s *boltstore.Store, out *LocalOperationResult) error {
	m := j.archive.manifest
	keys, err := s.ListGatewayKeys(ctx)
	if err != nil {
		return err
	}
	enabled := make([]string, 0, len(keys))
	for _, k := range keys {
		if k.Enabled && k.DeletedAt == nil {
			enabled = append(enabled, k.ID)
		}
	}
	count, err := s.QuarantineRestoredScheduledPrices(ctx, m.CreatedAt.UTC(), time.Now().UTC())
	if err != nil {
		return err
	}
	if err := s.InvalidateAdminAuthenticationForRestore(ctx); err != nil {
		return err
	}
	out.Restore = &RestoreResult{BackupID: m.BackupID, DataDir: j.dst.Storage.DataDir, PreviousDataDir: out.PreviousDataDir, LedgerSequence: m.LedgerWatermark.Sequence, UnlockPath: "primary", VaultVerified: true, QuarantinedScheduledPrices: count, SchemaVersionBefore: m.Metadata.SchemaVersion, SchemaVersionAfter: boltstore.LocalSchemaVersion, RestoredEnabledGatewayKeyCount: len(enabled), RestoredEnabledGatewayKeyIDs: enabled}
	if j.kind == localRestoreRescue {
		out.Restore.UnlockPath = "recovery"
		out.Restore.RecoveryAudited = true
	}
	return nil
}
