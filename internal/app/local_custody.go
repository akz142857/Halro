package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/akz142857/Halro/internal/audit"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/durable"
	"github.com/akz142857/Halro/internal/id"
	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/masterkey"
	"github.com/akz142857/Halro/internal/metadatajournal"
	"github.com/akz142857/Halro/internal/replication"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/vault"
)

type LocalInitialization struct {
	InstanceID         string `json:"instance_id"`
	KeyVersion         uint64 `json:"key_version"`
	Generation         uint64 `json:"wrapping_generation"`
	DescriptorRevision uint64 `json:"descriptor_revision,omitempty"`
	Initialized        bool   `json:"initialized"`
	PrimaryVerified    bool   `json:"primary_verified"`
	RecoveryVerified   bool   `json:"recovery_verified"`
}

var errLocalInit = errors.New("empty local storage requires explicit offline init with --recovery-key-file; check mounts before creating a new instance")

// A directory at the legacy lock pathname deliberately cannot be opened
// O_RDWR by old binaries. This also fences restores which replace the entire
// directory without ever inspecting the live database schema. Current Local
// processes take the same exclusive flock on the existing directory inode.
func acquireConfiguredLock(cfg config.Config) (*lock.Lock, error) {
	if cfg.Storage.MasterKey.Mode != config.MasterKeyModeLocal {
		return lock.Acquire(cfg.Storage.DataDir)
	}
	if err := checkLocalLayout(cfg); err != nil {
		return nil, err
	}
	return lock.AcquireExistingReadOnly(cfg.Storage.DataDir)
}

func checkLocalLayout(cfg config.Config) error {
	if cfg.Replication != nil || cfg.Storage.MasterKey.Local == nil {
		return errors.New("local custody requires a standalone instance and primary_file")
	}
	if err := replication.GuardStandaloneAccess(cfg.Storage.DataDir, false, "local custody"); err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Join(cfg.Storage.DataDir, ".halro.lock"))
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("missing local instance lock: check the configured mode and data volume")
	}
	for _, dir := range []string{cfg.Storage.DataDir, filepath.Dir(cfg.LedgerPath()), filepath.Dir(cfg.AuditPath())} {
		if d, err := os.Lstat(dir); err != nil || !d.IsDir() {
			return errors.New("local storage requires intact data, ledger and audit directories")
		}
	}
	// Earlier preview instances have the sealed DB and hidden lock only.
	// The visible copy guard must never be manufactured on an existing volume.
	visible := filepath.Join(cfg.Storage.DataDir, lock.LocalMarker)
	for _, path := range []string{
		cfg.MetadataPath(), cfg.LedgerPath(), cfg.AuditPath(),
		filepath.Join(cfg.Storage.DataDir, boltstore.MetadataJournalFileName),
		filepath.Join(cfg.Storage.DataDir, ".halro.lock", "local-v1"), visible,
	} {
		info, err := os.Lstat(path)
		if path == visible && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return errors.New("incomplete local storage: check data volume and restore matching state")
		}
	}
	return keypath.Outside(cfg.Storage.MasterKey.Local.PrimaryFile, ".", cfg.Storage.DataDir)
}

func openConfiguredReadOnly(cfg config.Config) (*boltstore.Store, error) {
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		return boltstore.OpenLocal(cfg.MetadataPath(), true)
	}
	return boltstore.OpenReadOnly(cfg.MetadataPath())
}

// Offline callers hold the configured instance lock. Keyless maintenance
// operations must pass the same authentication check as serve.
func openOfflineMetadata(ctx context.Context, cfg config.Config) (*boltstore.Store, error) {
	if cfg.Storage.MasterKey.Mode != config.MasterKeyModeLocal {
		return boltstore.Open(cfg.MetadataPath())
	}
	key, err := unlockMasterKey(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	return openLocalWriter(ctx, cfg, key)
}

// Recheck the actual write handle before journal replay or any mutation.
// The earlier read-only unlock alone cannot authenticate a replaced file.
func openLocalWriter(ctx context.Context, cfg config.Config, key []byte) (*boltstore.Store, error) {
	s, err := boltstore.OpenLocal(cfg.MetadataPath(), false)
	if err != nil {
		return nil, err
	}
	candidate, err := unlockMasterKey(ctx, cfg, s)
	defer clear(candidate)
	if err == nil && subtle.ConstantTimeCompare(candidate, key) != 1 {
		err = errors.New("local instance changed after preflight")
	}
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return s, nil
}

func inspectLocal(ctx context.Context, cfg config.Config, full bool) (LocalInitialization, error) {
	if err := checkLocalLayout(cfg); err != nil {
		return LocalInitialization{}, err
	}
	s, err := boltstore.OpenLocal(cfg.MetadataPath(), true)
	if err != nil {
		return LocalInitialization{}, err
	}
	key, result, err := openLocalSlot(ctx, s, masterkey.KeySlotPrimary, cfg.Storage.MasterKey.Local.PrimaryFile)
	if err == nil && full {
		err = verifyCustodySnapshot(ctx, cfg, s, key)
	}
	clear(key)
	return result, errors.Join(err, s.Close())
}

// Only explicit offline preflight needs an exact projection. Startup must
// still be allowed to replay an authenticated tail after a crash.
func verifyCustodySnapshot(ctx context.Context, cfg config.Config, s *boltstore.Store, key []byte) error {
	v, err := vault.New(key)
	if err != nil {
		return err
	}
	defer v.Close()
	if err := verifyVaultKeyCheck(s, v); err != nil {
		return err
	}
	state, err := s.MetadataJournalState()
	if err != nil {
		return err
	}
	journalKey, err := loadMetadataJournalHMACKey(s, v, key)
	if err != nil {
		return err
	}
	defer clear(journalKey)
	head, err := metadatajournal.Verify(state.Path, journalKey)
	if err != nil {
		return err
	}
	if state.Epoch == 0 || head.Epoch != state.Epoch || head.Sequence != state.Applied || head.TrimmedThrough > state.Applied {
		return errors.New("metadata journal and projection differ: run doctor before retrying")
	}
	if _, err := verifyAuditSnapshot(ctx, cfg, s, v, key); err != nil {
		return err
	}
	if _, err := verifyLedgerSnapshot(ctx, cfg, s, v, key); err != nil {
		return err
	}
	return ctx.Err()
}

// Authenticate the whole pair, including the offline Recovery ciphertext,
// without requiring its key on each restart. No path is persisted.
func localDigest(s *boltstore.Store, instance string, d masterkey.KeySlotDescriptor, k boltstore.VaultKeyring) ([]byte, error) {
	operations, err := s.LocalOperations()
	if err != nil {
		return nil, err
	}
	return localDigestWithHistory(s, instance, d, k, operations)
}
func localDigestWithHistory(s *boltstore.Store, instance string, d masterkey.KeySlotDescriptor, k boltstore.VaultKeyring, operations []byte) ([]byte, error) {
	audit, err := s.AuditHMACEnvelope()
	if err != nil {
		return nil, err
	}
	ledger, err := s.LedgerHMACEnvelope()
	if err != nil {
		return nil, err
	}
	journal, err := s.MetadataJournalHMACEnvelope()
	if err != nil {
		return nil, err
	}
	fields := []any{"local", boltstore.LocalSchemaVersion, instance, d, k, audit, ledger, journal}
	if len(operations) > 0 {
		fields = append(fields, operations)
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	return digest[:], nil
}

const localSealID = "system:local-custody:v1"

func openLocalSlot(ctx context.Context, s *boltstore.Store, p masterkey.KeySlotPurpose, path string) ([]byte, LocalInitialization, error) {
	var empty LocalInitialization
	if _, err := s.AuditCheckpoint(); err != nil {
		return nil, empty, err
	}
	instance, seal, err := s.LocalIdentity()
	if err != nil {
		return nil, empty, err
	}
	d, err := s.KeySlotDescriptor(ctx)
	if err != nil {
		return nil, empty, errors.New("cannot read local slot descriptor")
	}
	slot, err := masterkey.LocalSlot(d, p)
	if err != nil {
		return nil, empty, err
	}
	k, err := s.VaultKeyring()
	if err != nil || k.ActiveFingerprint != d.MasterKeyFingerprint || k.PreviousFingerprint != "" || len(k.RecoveryEnvelope) != 0 {
		return nil, empty, errors.New("inconsistent local keyring")
	}
	binding := masterkey.LocalBinding{InstanceID: instance, KeyVersion: k.ActiveKeyVersion, Generation: d.ActiveGeneration}
	u := masterkey.LocalUnwrapper{Binding: binding, Purpose: p, Path: path}
	key, err := u.Unwrap(ctx, slot)
	if err != nil {
		return nil, empty, err
	}
	if err := verifyLocalState(s, key, instance, d, k, seal); err != nil {
		clear(key)
		return nil, empty, err
	}
	return key, LocalInitialization{InstanceID: instance, KeyVersion: k.ActiveKeyVersion, Generation: d.ActiveGeneration, DescriptorRevision: d.Revision, PrimaryVerified: p == masterkey.KeySlotPrimary, RecoveryVerified: p == masterkey.KeySlotRecovery}, nil
}

func verifyLocalState(s *boltstore.Store, key []byte, instance string, d masterkey.KeySlotDescriptor, k boltstore.VaultKeyring, seal []byte) error {
	if keyFingerprint(key) != k.ActiveFingerprint {
		return errors.New("local master key fingerprint mismatch")
	}
	v, err := vault.New(key)
	if err != nil {
		return err
	}
	defer v.Close()
	if err := verifyVaultKeyCheck(s, v); err != nil {
		return err
	}
	digest, err := localDigest(s, instance, d, k)
	if err != nil {
		return err
	}
	actual, err := v.DecryptCredential(localSealID, vaultKeyCheckProvider, vaultKeyCheckAudience, seal)
	defer clear(actual)
	if err != nil || !bytes.Equal(actual, digest) {
		return errors.New("local custody record authentication failed")
	}
	return nil
}

func installLocalSlots(ctx context.Context, s *boltstore.Store, log *audit.Log, dek []byte, primary, recovery string) error {
	instance, err := id.New("ins")
	if err != nil {
		return err
	}
	instance, err = s.SeedInstanceID(instance)
	if err != nil {
		return err
	}
	k, err := s.VaultKeyring()
	if err != nil {
		return err
	}
	d, err := masterkey.NewKeySlotDescriptor(k.ActiveFingerprint)
	if err != nil {
		return err
	}
	if err := s.PutKeySlotDescriptor(ctx, d); err != nil {
		return err
	}
	b := masterkey.LocalBinding{InstanceID: instance, KeyVersion: k.ActiveKeyVersion, Generation: d.ActiveGeneration}
	var previous []byte
	for _, item := range []struct {
		purpose masterkey.KeySlotPurpose
		path    string
	}{{masterkey.KeySlotPrimary, primary}, {masterkey.KeySlotRecovery, recovery}} {
		key, err := masterkey.LoadLocalKey(item.path)
		if err != nil {
			return fmt.Errorf("cannot read local %s key: %w", item.purpose, err)
		}
		defer clear(key)
		if subtle.ConstantTimeCompare(previous, key) == 1 || subtle.ConstantTimeCompare(key, dek) == 1 {
			return errors.New("local keys must be independent")
		}
		previous = key
		pending, err := b.Wrap(item.purpose, key, dek)
		if err != nil {
			return err
		}
		next, added, err := s.AddKeySlot(ctx, pending, d.Revision, time.Now())
		if err != nil {
			return err
		}
		u := masterkey.LocalUnwrapper{Binding: b, Purpose: item.purpose, Path: item.path}
		var verified *masterkey.SlotTransition
		d, verified, err = s.VerifyKeySlot(ctx, pending.ID, next.Revision, 1, u, vaultCandidateVerifier{store: s}, time.Now())
		if err != nil {
			return err
		}
		for _, transition := range []*masterkey.SlotTransition{added, verified} {
			if transition == nil {
				return errors.New("missing local slot transition")
			}
			eventID, err := id.New("aud")
			if err != nil {
				return err
			}
			if _, err := log.Append(ctx, audit.Event{EventID: eventID, OccurredAt: transition.OccurredAt, ActorType: "local_cli",
				Action: transition.AuditAction(), TargetType: "master_key_slot", TargetID: transition.SlotID, Outcome: "success"}); err != nil {
				return err
			}
		}
	}
	if err := checkpointAudit(s, log.Summary()); err != nil {
		return err
	}
	digest, err := localDigest(s, instance, d, k)
	if err != nil {
		return err
	}
	v, err := vault.New(dek)
	if err != nil {
		return err
	}
	defer v.Close()
	seal, err := v.EncryptCredential(localSealID, vaultKeyCheckProvider, vaultKeyCheckAudience, digest)
	if err != nil {
		return err
	}
	return s.FinishLocalInitialization(d, seal)
}

// InitializeLocal publishes a fresh standalone instance only. No branch
// converts existing storage or uses Recovery during ordinary startup.
func InitializeLocal(ctx context.Context, cfg config.Config, configPath, recovery string, ifNeeded bool) (LocalInitialization, error) {
	var empty LocalInitialization
	if cfg.Storage.MasterKey.Mode != config.MasterKeyModeLocal || cfg.Storage.MasterKey.Local == nil || cfg.Replication != nil {
		return empty, errors.New("expected standalone local configuration")
	}
	if err := cfg.Validate(config.LoadOptions{SkipListenerValidation: true}); err != nil {
		return empty, err
	}
	data := cfg.Storage.DataDir
	primary := cfg.Storage.MasterKey.Local.PrimaryFile
	if err := keypath.Outside(primary, ".", filepath.Dir(configPath), data); err != nil {
		return empty, err
	}
	if ifNeeded {
		if recovery != "" {
			return empty, errors.New("choose either --if-needed or --recovery-key-file")
		}
		l, err := acquireConfiguredLock(cfg)
		if err != nil {
			return empty, err
		}
		defer l.Close()
		return inspectLocal(ctx, cfg, true)
	}
	if recovery == "" {
		return empty, errLocalInit
	}
	guard, err := lock.AcquireInitialization(data)
	if err != nil {
		return empty, err
	}
	defer guard.Close()
	if info, err := os.Lstat(data); err == nil {
		if !info.IsDir() {
			return empty, errors.New("local data path must be a directory")
		}
		entries, err := os.ReadDir(data)
		if err != nil {
			return empty, err
		}
		if len(entries) > 0 {
			return empty, errors.New("local init requires empty storage")
		}
	} else if !os.IsNotExist(err) {
		return empty, err
	}
	if !filepath.IsAbs(recovery) || filepath.Clean(recovery) != recovery {
		return empty, errors.New("use an absolute recovery key file path")
	}
	if err := keypath.Outside(recovery, ".", filepath.Dir(configPath), data, filepath.Dir(primary)); err != nil {
		return empty, err
	}
	if err := keypath.Outside(primary, filepath.Dir(recovery)); err != nil {
		return empty, err
	}
	parent := filepath.Dir(data)
	stage, err := os.MkdirTemp(parent, ".halro-local-")
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(stage)
	staged := cfg
	staged.Storage.DataDir = stage
	if err := os.Mkdir(filepath.Join(stage, ".halro.lock"), 0700); err != nil {
		return empty, err
	}
	// Keep the lock directory non-empty when an archive tool omits
	// empty directories. Never recreate it on an existing instance.
	marker, err := os.OpenFile(filepath.Join(stage, ".halro.lock", "local-v1"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return empty, err
	}
	if err := errors.Join(marker.Sync(), marker.Close(), durable.SyncDirectory(filepath.Join(stage, ".halro.lock"))); err != nil {
		return empty, err
	}
	dek := make([]byte, vault.MasterKeySize)
	defer clear(dek)
	if _, err := rand.Read(dek); err != nil {
		return empty, err
	}
	s, err := boltstore.Open(staged.MetadataPath())
	if err != nil {
		return empty, err
	}
	if err := initializeVault(staged, s, bytes.Clone(dek), func(log *audit.Log) error { return installLocalSlots(ctx, s, log, dek, primary, recovery) }); err != nil {
		return empty, err
	}
	clear(dek)
	visible, err := os.OpenFile(filepath.Join(stage, lock.LocalMarker), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return empty, err
	}
	if err := errors.Join(visible.Sync(), visible.Close()); err != nil {
		return empty, err
	}
	result, err := inspectLocal(ctx, staged, true)
	if err != nil {
		return empty, err
	}
	verify, err := boltstore.OpenLocal(staged.MetadataPath(), true)
	if err != nil {
		return empty, err
	}
	candidate, _, checkErr := openLocalSlot(ctx, verify, masterkey.KeySlotRecovery, recovery)
	clear(candidate)
	if err := errors.Join(checkErr, verify.Close(), ctx.Err()); err != nil {
		return empty, err
	}
	for _, dir := range []string{filepath.Dir(staged.LedgerPath()), filepath.Dir(staged.AuditPath()), stage} {
		if err := durable.SyncDirectory(dir); err != nil {
			return empty, err
		}
	}
	// POSIX rename can atomically replace an empty directory. os.Rename
	// rejects even an empty existing directory. A concurrent non-empty
	// destination is never removed.
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if err := unix.Rename(stage, data); err != nil {
		return empty, fmt.Errorf("publish local instance: %w", err)
	}
	if err := durable.SyncDirectory(parent); err != nil {
		return empty, fmt.Errorf("local instance published but parent sync failed; verify before retrying: %w", err)
	}
	result.Initialized = true
	result.RecoveryVerified = true
	return result, nil
}

// InspectLocalKeySlots verifies the primary and the sealed pair. VerifiedAt
// describes the last slot verification, not a new offline recovery drill.
func InspectLocalKeySlots(ctx context.Context, cfg config.Config) (KMSKeySlotStatusResult, error) {
	var empty KMSKeySlotStatusResult
	if cfg.Storage.MasterKey.Mode != config.MasterKeyModeLocal {
		return empty, errors.New("expected local mode")
	}
	guard, err := acquireConfiguredLock(cfg)
	if err != nil {
		return empty, err
	}
	defer guard.Close()
	s, err := openConfiguredReadOnly(cfg)
	if err != nil {
		return empty, err
	}
	defer s.Close()
	key, err := unlockMasterKey(ctx, cfg, s)
	clear(key)
	if err != nil {
		return empty, err
	}
	d, err := s.KeySlotDescriptor(ctx)
	if err != nil {
		return empty, err
	}
	return slotStatus(d), nil
}
