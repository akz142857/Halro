package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/akz142857/Halro/internal/audit"
	"github.com/akz142857/Halro/internal/backup"
	"github.com/akz142857/Halro/internal/buildinfo"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/durable"
	"github.com/akz142857/Halro/internal/gateway"
	"github.com/akz142857/Halro/internal/governance"
	"github.com/akz142857/Halro/internal/id"
	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/ledger"
	"github.com/akz142857/Halro/internal/masterkey"
	"github.com/akz142857/Halro/internal/replication"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/usage"
	"github.com/akz142857/Halro/internal/vault"
)

func CreateBackup(
	ctx context.Context,
	cfg config.Config,
	configPath string,
	outputPath string,
	backupKey []byte,
) (backup.Manifest, error) {
	return CreateBackupWithOptions(ctx, cfg, configPath, outputPath, backupKey, CreateBackupOptions{})
}

type CreateBackupOptions struct {
	Replica bool
	// NewKeyFile is explicit enrollment. Never generate a scheduled backup key.
	NewKeyFile string
}

func CreateBackupWithOptions(
	ctx context.Context,
	cfg config.Config,
	configPath string,
	outputPath string,
	backupKey []byte,
	options CreateBackupOptions,
) (backup.Manifest, error) {
	if err := ctx.Err(); err != nil {
		return backup.Manifest{}, err
	}
	if options.Replica {
		if cfg.Replication == nil {
			return backup.Manifest{}, errors.New("backup --replica requires replication configuration")
		}
		if err := replication.RequireMemberRuntime(cfg.Storage.DataDir, true, "backup create --replica"); err != nil {
			return backup.Manifest{}, err
		}
	} else if cfg.Replication != nil {
		return backup.Manifest{}, errors.New("an HA member backup requires explicit --replica on a stopped Replica")
	}
	absoluteConfig, err := filepath.Abs(configPath)
	if err != nil {
		return backup.Manifest{}, err
	}
	absoluteOutput, err := filepath.Abs(outputPath)
	if err != nil {
		return backup.Manifest{}, err
	}
	if options.NewKeyFile == "" && len(backupKey) != 32 {
		return backup.Manifest{}, errors.New("backup requires a 32-byte independent key")
	}
	if options.NewKeyFile != "" && len(backupKey) != 0 {
		return backup.Manifest{}, errors.New("choose an existing backup key or create a new one, not both")
	}
	if keypath.Outside(absoluteOutput, cfg.Storage.DataDir) != nil {
		return backup.Manifest{}, errors.New("backup output must be outside the live data directory")
	}
	dataLock, err := acquireMaintenanceLock(cfg)
	if err != nil {
		return backup.Manifest{}, fmt.Errorf("acquire offline backup lock: %w", err)
	}
	defer dataLock.Close()
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeFile {
		if err := verifyFileBinding(ctx, cfg); err != nil {
			return backup.Manifest{}, fmt.Errorf("verify backup source: %w", err)
		}
	}
	var metadata *boltstore.Store
	if options.Replica {
		metadata, err = boltstore.OpenReplica(cfg.MetadataPath())
	} else {
		metadata, err = openOfflineMetadata(ctx, cfg)
	}
	if err != nil {
		return backup.Manifest{}, err
	}
	defer metadata.Close()
	var masterKey []byte
	if options.Replica {
		masterKey, err = unlockMemberMasterKey(ctx, cfg)
	} else {
		masterKey, err = unlockMasterKey(ctx, cfg, metadata)
	}
	if err != nil {
		return backup.Manifest{}, err
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		defer clear(masterKey)
		if err := verifyCustodySnapshot(ctx, cfg, metadata, masterKey); err != nil {
			return backup.Manifest{}, err
		}
		if err := attachMetadataJournalForCLI(ctx, cfg, metadata, "local backup"); err != nil {
			return backup.Manifest{}, err
		}
		if options.NewKeyFile == "" {
			if err := verifyLocalBackupKey(ctx, metadata, backupKey); err != nil {
				return backup.Manifest{}, err
			}
		}
		if options.NewKeyFile != "" && keypath.Outside(options.NewKeyFile, filepath.Dir(cfg.Storage.MasterKey.Local.PrimaryFile)) != nil {
			return backup.Manifest{}, errors.New("use a separate directory for the backup key")
		}
	}
	if subtle.ConstantTimeCompare(masterKey, backupKey) == 1 {
		clear(masterKey)
		return backup.Manifest{}, errors.New("backup key must be independent of the master key")
	}
	fingerprint := sha256.Sum256(masterKey)
	fingerprintText := "sha256:" + hex.EncodeToString(fingerprint[:])
	var memberState *replication.MemberState
	var memberClusterKey []byte
	if options.Replica {
		state, stateErr := replication.ReadStateWithMasterKey(cfg.ReplicationStatePath(), masterKey)
		if stateErr != nil {
			clear(masterKey)
			return backup.Manifest{}, stateErr
		}
		if state.Role != replication.RoleReplica || state.AppliedIndex != state.DurableIndex {
			clear(masterKey)
			return backup.Manifest{}, errors.New("Replica backup requires role=replica and applied_index == durable_index")
		}
		memberState = &state
		derived, deriveErr := replication.DeriveClusterKey(masterKey, state.Incarnation)
		if deriveErr != nil {
			clear(masterKey)
			return backup.Manifest{}, deriveErr
		}
		memberClusterKey = append([]byte(nil), derived[:]...)
		clear(derived[:])
		defer clear(memberClusterKey)
	}
	secretVault, err := vault.New(masterKey)
	if err != nil {
		clear(masterKey)
		return backup.Manifest{}, err
	}
	if err := verifyVaultKeyCheck(metadata, secretVault); err != nil {
		secretVault.Close()
		clear(masterKey)
		return backup.Manifest{}, err
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		if _, err := backupProviderObjectFiles(ctx, metadata, filepath.Join(cfg.Storage.DataDir, "provider-objects"), secretVault); err != nil {
			secretVault.Close()
			return backup.Manifest{}, err
		}
	}
	auditKey, err := loadAuditHMACKey(metadata, secretVault, masterKey)
	if err != nil {
		secretVault.Close()
		clear(masterKey)
		return backup.Manifest{}, err
	}
	ledgerKey, err := loadLedgerHMACKey(metadata, secretVault, masterKey)
	if err != nil {
		secretVault.Close()
		clear(masterKey)
		clear(auditKey)
		return backup.Manifest{}, err
	}
	if options.Replica {
		governanceKey, deriveErr := vault.DeriveGovernanceHMACKey(ledgerKey)
		if deriveErr != nil {
			secretVault.Close()
			clear(masterKey)
			clear(auditKey)
			clear(ledgerKey)
			return backup.Manifest{}, deriveErr
		}
		metadataKey, loadErr := loadMetadataJournalHMACKey(metadata, secretVault, masterKey)
		if loadErr == nil {
			loadErr = recoverReplicaForBackup(cfg, *memberState, memberClusterKey, ledgerKey, auditKey, governanceKey, metadataKey)
		}
		clear(governanceKey)
		clear(metadataKey)
		if loadErr != nil {
			secretVault.Close()
			clear(masterKey)
			clear(auditKey)
			clear(ledgerKey)
			return backup.Manifest{}, loadErr
		}
	}
	secretVault.Close()
	clear(masterKey)
	var auditLog *audit.Log
	if options.Replica {
		auditLog, err = audit.OpenWithOptions(cfg.AuditPath(), auditKey, audit.Options{Replica: true, RequireExisting: true})
	} else {
		auditLog, err = audit.Open(cfg.AuditPath(), auditKey)
	}
	clear(auditKey)
	if err != nil {
		clear(ledgerKey)
		return backup.Manifest{}, err
	}
	defer auditLog.Close()
	if err := verifyBackupAuditCheckpoint(metadata, auditLog.Summary(), options.Replica); err != nil {
		clear(ledgerKey)
		return backup.Manifest{}, err
	}
	if options.NewKeyFile != "" {
		if err := createBackupKey(cfg, absoluteConfig, absoluteOutput, options.NewKeyFile); err != nil {
			clear(ledgerKey)
			return backup.Manifest{}, err
		}
		if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
			backupKey, err = masterkey.LoadLocalKey(options.NewKeyFile)
			if err == nil {
				err = verifyLocalBackupKey(ctx, metadata, backupKey)
			}
		} else {
			backupKey, err = backup.LoadKeyFile(options.NewKeyFile)
		}
		defer clear(backupKey)
		if err != nil {
			clear(ledgerKey)
			return backup.Manifest{}, err
		}
	}
	if !options.Replica {
		if err := appendBackupAudit(ctx, metadata, auditLog, "requested", ""); err != nil {
			clear(ledgerKey)
			return backup.Manifest{}, err
		}
	}
	manifest, createErr := createBackupSnapshot(
		ctx, cfg, absoluteConfig, absoluteOutput, backupKey, metadata, fingerprintText, ledgerKey, memberState, memberClusterKey,
	)
	clear(ledgerKey)
	if options.Replica {
		return manifest, createErr
	}
	outcome := "success"
	reason := ""
	if createErr != nil {
		outcome = "failure"
		reason = "backup_create_failed"
	}
	auditErr := appendBackupAudit(ctx, metadata, auditLog, outcome, reason)
	if createErr != nil || auditErr != nil {
		return backup.Manifest{}, errors.Join(createErr, auditErr)
	}
	return manifest, nil
}

func recoverReplicaForBackup(
	cfg config.Config,
	state replication.MemberState,
	clusterKey, ledgerKey, auditKey, governanceKey, metadataKey []byte,
) error {
	journal, err := replication.OpenExistingOrderingJournal(
		cfg.OrderingJournalPath(), clusterKey, state.ClusterID, state.Incarnation,
		state.DurableIndex, state.OrderingHeadMAC,
	)
	if err != nil {
		return err
	}
	defer journal.Close()
	head, _, headMAC := journal.Head()
	if head != state.DurableIndex || headMAC != state.OrderingHeadMAC {
		return errors.New("Replica backup requires runtime recovery because ordering is ahead of authenticated member state")
	}
	source, err := replication.NewNativeSource(replication.NativeSourceOptions{
		LedgerPath: cfg.LedgerPath(), AuditPath: cfg.AuditPath(), GovernancePath: cfg.GovernancePath(),
		MetadataPath: filepathMetadataJournal(cfg), ProviderObjectDir: providerObjectSourceDir(cfg),
		LedgerKey: ledgerKey, AuditKey: auditKey, GovernanceKey: governanceKey, MetadataKey: metadataKey,
	})
	if err != nil {
		return err
	}
	defer source.Close()
	if err := replication.RecoverReplicaStores(journal, source); err != nil {
		return fmt.Errorf("reconcile Replica stores before backup: %w", err)
	}
	want, err := journal.StoreCursorsThrough(state.AppliedIndex)
	if err != nil {
		return err
	}
	for store := replication.StoreLedger; store <= replication.StoreMetadata; store++ {
		actual, err := source.Cursor(store)
		if err != nil {
			return err
		}
		if actual != want[store-replication.StoreLedger] {
			return fmt.Errorf("Replica backup store %s ended at %d/%d, want authenticated applied prefix %d/%d",
				replicationStoreName(store), actual.Generation, actual.Sequence,
				want[store-replication.StoreLedger].Generation, want[store-replication.StoreLedger].Sequence)
		}
	}
	return nil
}

func verifyBackupAuditCheckpoint(metadata *boltstore.Store, summary audit.Summary, readOnly bool) error {
	if !readOnly {
		return reconcileAuditCheckpoint(metadata, summary)
	}
	checkpoint, err := metadata.AuditCheckpoint()
	if err != nil {
		return fmt.Errorf("load audit checkpoint: %w", err)
	}
	if checkpoint.Records > summary.Records || checkpoint.Records == summary.Records &&
		(checkpoint.Bytes != summary.Bytes || checkpoint.LastHash != summary.LastHash) {
		return errors.New("audit log does not match its trusted checkpoint")
	}
	return nil
}

func verifyGovernanceReplicaBackup(metadata *boltstore.Store, log *governance.Log, key []byte) error {
	summary := log.Summary()
	anchor, err := metadata.GovernanceJournalAnchor()
	if err != nil {
		if errors.Is(err, boltstore.ErrNotFound) && summary.Records == 0 {
			_, replayErr := log.Replay(func(record governance.Record) error { return record.Event.Validate() })
			return replayErr
		}
		return errGovernanceAnchorMismatch
	}
	if !governance.VerifyJournalAnchorAuth(key, anchor.Sequence, anchor.Offset, anchor.Hash, anchor.Authentication) ||
		anchor.Sequence > summary.Records || anchor.Offset > summary.Bytes {
		return errGovernanceAnchorMismatch
	}
	anchorMatched := false
	_, err = log.Replay(func(record governance.Record) error {
		if err := record.Event.Validate(); err != nil {
			return err
		}
		if record.Sequence == anchor.Sequence {
			if record.Offset != anchor.Offset || record.Hash != anchor.Hash {
				return errGovernanceAnchorMismatch
			}
			anchorMatched = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !anchorMatched {
		return errGovernanceAnchorMismatch
	}
	return nil
}

func replicationStoreName(store replication.Store) string {
	switch store {
	case replication.StoreLedger:
		return "ledger"
	case replication.StoreAudit:
		return "audit"
	case replication.StoreGovernance:
		return "governance"
	case replication.StoreMetadata:
		return "metadata"
	default:
		return "unknown"
	}
}

func VerifyBackup(path string, backupKey []byte) (backup.Manifest, error) {
	return backup.Verify(path, backupKey)
}

type RestoreResult struct {
	BackupID                       string   `json:"backup_id"`
	DataDir                        string   `json:"data_dir"`
	PreviousDataDir                string   `json:"previous_data_dir"`
	LedgerSequence                 uint64   `json:"ledger_sequence"`
	UnlockPath                     string   `json:"unlock_path"`
	VaultVerified                  bool     `json:"vault_verified"`
	RecoveryAudited                bool     `json:"recovery_audited"`
	QuarantinedScheduledPrices     int      `json:"quarantined_scheduled_prices"`
	SchemaVersionBefore            uint64   `json:"schema_version_before"`
	SchemaVersionAfter             uint64   `json:"schema_version_after"`
	RestoredEnabledGatewayKeyCount int      `json:"restored_enabled_gateway_key_count"`
	RestoredEnabledGatewayKeyIDs   []string `json:"restored_enabled_gateway_key_ids"`
	ClusterIncarnation             string   `json:"cluster_incarnation,omitempty"`
	ClusterRole                    string   `json:"cluster_role,omitempty"`
}

type RestoreOptions struct {
	RecoveryKeyFile     string
	OperationID         string
	ConfigPath          string
	UseRecoverySlot     bool
	ConfirmRecoverySlot string
	NewIncarnation      string
}

func RestoreBackup(
	ctx context.Context,
	cfg config.Config,
	archivePath string,
	backupKey []byte,
	confirmBackupID string,
) (RestoreResult, error) {
	return RestoreBackupWithOptions(ctx, cfg, archivePath, backupKey, confirmBackupID, RestoreOptions{})
}

func RestoreBackupWithOptions(
	ctx context.Context,
	cfg config.Config,
	archivePath string,
	backupKey []byte,
	confirmBackupID string,
	options RestoreOptions,
) (RestoreResult, error) {
	recorder := &kmsAuditRecorder{}
	return restoreBackupWithFactory(withKMSAuditRecorder(ctx, recorder), cfg, archivePath, backupKey, confirmBackupID, options, defaultKMSWrapperFactory)
}

func restoreBackupWithFactory(
	ctx context.Context,
	cfg config.Config,
	archivePath string,
	backupKey []byte,
	confirmBackupID string,
	options RestoreOptions,
	factory kmsWrapperFactory,
) (RestoreResult, error) {
	if err := ctx.Err(); err != nil {
		return RestoreResult{}, err
	}
	manifest, err := backup.Verify(archivePath, backupKey)
	if err != nil {
		return RestoreResult{}, err
	}
	if confirmBackupID == "" || confirmBackupID != manifest.BackupID {
		return RestoreResult{}, errors.New("restore confirmation must exactly match the verified backup id")
	}
	if manifest.FormatVersion == 5 || cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		return restoreLocalArchive(ctx, cfg, manifest, archivePath, backupKey, options)
	}
	if options.RecoveryKeyFile != "" || options.OperationID != "" {
		return RestoreResult{}, errors.New("Local recovery options require a Local v5 archive")
	}
	isHABackup := manifest.FormatVersion == 4
	if isHABackup {
		if cfg.Replication == nil || options.NewIncarnation == "" || options.NewIncarnation == manifest.ClusterIncarnation {
			return RestoreResult{}, errors.New("HA restore requires replication configuration and a new --incarnation")
		}
	} else if cfg.Replication != nil {
		return RestoreResult{}, errors.New("a Standalone backup cannot be restored directly as an HA member; restore Standalone then seed the cluster")
	} else if options.NewIncarnation != "" {
		return RestoreResult{}, errors.New("--incarnation is valid only for an HA backup restore")
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeFile && keypath.Outside(cfg.Storage.MasterKey.File, cfg.Storage.DataDir) != nil {
		return RestoreResult{}, errors.New("restore requires storage.master_key.file outside storage.data_dir")
	}
	purpose := masterkey.KeySlotPrimary
	unlockPath := "primary"
	if options.UseRecoverySlot {
		if cfg.Storage.MasterKey.Mode != config.MasterKeyModeKeySlots ||
			options.ConfirmRecoverySlot == "" || options.ConfirmRecoverySlot != cfg.Storage.MasterKey.RecoverySlot {
			return RestoreResult{}, errors.New("Recovery restore requires exact confirmation of storage.master_key.recovery_slot")
		}
		purpose = masterkey.KeySlotRecovery
		unlockPath = "recovery"
	} else if options.ConfirmRecoverySlot != "" {
		return RestoreResult{}, errors.New("Recovery Slot confirmation requires explicit Recovery restore mode")
	}

	dataParent := filepath.Dir(cfg.Storage.DataDir)
	stagingRoot, err := os.MkdirTemp(dataParent, ".halro-restore-stage-*")
	if err != nil {
		return RestoreResult{}, err
	}
	defer os.RemoveAll(stagingRoot)
	if err := os.Chmod(stagingRoot, 0o700); err != nil {
		return RestoreResult{}, err
	}
	extractRoot := filepath.Join(stagingRoot, "extract")
	extracted, err := backup.Extract(archivePath, backupKey, extractRoot)
	if err != nil {
		return RestoreResult{}, err
	}
	if extracted.BackupID != confirmBackupID {
		return RestoreResult{}, errors.New("archive changed during restore; verify and confirm the backup again")
	}
	stageData := filepath.Join(extractRoot, "data")
	if isHABackup {
		// Archived member files are evidence only. Reusing their term,
		// incarnation or ordering prefix would let a retained old PVC rejoin the
		// restored cluster.
		if err := os.RemoveAll(filepath.Join(stageData, replication.ClusterDirectoryName)); err != nil {
			return RestoreResult{}, fmt.Errorf("remove archived cluster evidence before restore: %w", err)
		}
	}
	archiveMetadata := filepath.Join(stageData, "metadata.db")
	stageMetadata := filepath.Join(stageData, cfg.Storage.MetadataFile)
	if archiveMetadata != stageMetadata {
		if err := os.Rename(archiveMetadata, stageMetadata); err != nil {
			return RestoreResult{}, err
		}
	}
	// The archived journal is evidence, not state to resume. A restore is a
	// whole-file publish of the projection, so the chain the archive carries
	// stops describing the database the moment it is published (§6.1.4, §12.2).
	// It is withdrawn before validation, because validation is also where the
	// restored directory's own epoch is opened — and that has to be a new one,
	// not a continuation of somebody else's chain.
	if err := os.Remove(filepath.Join(stageData, boltstore.MetadataJournalFileName)); err != nil &&
		!errors.Is(err, os.ErrNotExist) {
		return RestoreResult{}, fmt.Errorf("withdraw the archived metadata journal: %w", err)
	}
	if err := validateRestoreStage(ctx, cfg, stageData, manifest, purpose, factory); err != nil {
		return RestoreResult{}, err
	}
	stageStore, err := boltstore.OpenForWholeFilePublish(stageMetadata)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("open staged metadata for authentication invalidation: %w", err)
	}
	schemaVersionAfter, schemaErr := stageStore.SchemaVersion()
	gatewayKeys, gatewayKeysErr := stageStore.ListGatewayKeys(ctx)
	restoredEnabledGatewayKeyIDs := make([]string, 0, len(gatewayKeys))
	if gatewayKeysErr == nil {
		for _, key := range gatewayKeys {
			if key.Enabled && key.DeletedAt == nil {
				restoredEnabledGatewayKeyIDs = append(restoredEnabledGatewayKeyIDs, key.ID)
			}
		}
	}
	quarantined, quarantineErr := stageStore.QuarantineRestoredScheduledPrices(ctx, manifest.CreatedAt.UTC(), time.Now().UTC())
	invalidateErr := stageStore.InvalidateAdminAuthenticationForRestore(ctx)
	closeErr := stageStore.Close()
	if err := errors.Join(schemaErr, gatewayKeysErr, quarantineErr, invalidateErr, closeErr); err != nil {
		return RestoreResult{}, fmt.Errorf("invalidate restored admin authentication: %w", err)
	}
	if isHABackup {
		stageCfg := cfg
		stageCfg.Storage.DataDir = stageData
		if err := EstablishMemberState(ctx, stageCfg, replication.RolePrimary, options.NewIncarnation, 1); err != nil {
			return RestoreResult{}, fmt.Errorf("establish restored HA incarnation: %w", err)
		}
	}

	// A copy can lose both filesystem markers. Check the live database
	// before manufacturing a PID file and again under the publication lock.
	if err := checkRestoreTarget(cfg); err != nil {
		return RestoreResult{}, err
	}
	liveLock, err := lock.Acquire(cfg.Storage.DataDir)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("acquire offline restore lock: %w", err)
	}
	defer liveLock.Close()
	publication, err := lockRestorePublication(ctx, cfg, manifest.MasterKeyFingerprint)
	if err != nil {
		return RestoreResult{}, err
	}
	defer publication.Close()
	if err := checkRestoreTarget(cfg); err != nil {
		return RestoreResult{}, err
	}
	stageLock, err := lock.Acquire(stageData)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("lock staged restore: %w", err)
	}
	defer stageLock.Close()
	previousDataDir, err := reservePreviousDataPath(dataParent)
	if err != nil {
		return RestoreResult{}, err
	}
	if err := os.Rename(cfg.Storage.DataDir, previousDataDir); err != nil {
		return RestoreResult{}, fmt.Errorf("preserve current data directory: %w", err)
	}
	if err := os.Rename(stageData, cfg.Storage.DataDir); err != nil {
		rollbackErr := os.Rename(previousDataDir, cfg.Storage.DataDir)
		return RestoreResult{}, errors.Join(fmt.Errorf("publish restored data directory: %w", err), rollbackErr)
	}
	if err := durable.SyncDirectory(dataParent); err != nil {
		publicationErr := fmt.Errorf("sync restored data directory publication: %w", err)
		removeCandidateErr := os.Rename(cfg.Storage.DataDir, stageData)
		if removeCandidateErr != nil {
			return RestoreResult{}, errors.Join(publicationErr, fmt.Errorf("remove unsynced restored data directory: %w", removeCandidateErr))
		}
		restorePreviousErr := os.Rename(previousDataDir, cfg.Storage.DataDir)
		if restorePreviousErr != nil {
			republishErr := os.Rename(stageData, cfg.Storage.DataDir)
			var republishContext error
			if republishErr != nil {
				republishContext = fmt.Errorf("republish restored candidate after rollback failure: %w", republishErr)
			}
			return RestoreResult{}, errors.Join(
				publicationErr,
				fmt.Errorf("restore previous data directory: %w", restorePreviousErr),
				republishContext,
			)
		}
		rollbackSyncErr := durable.SyncDirectory(dataParent)
		return RestoreResult{}, errors.Join(publicationErr, rollbackSyncErr)
	}
	return RestoreResult{
		BackupID: manifest.BackupID, DataDir: cfg.Storage.DataDir,
		PreviousDataDir: previousDataDir, LedgerSequence: manifest.LedgerWatermark.Sequence,
		UnlockPath: unlockPath, VaultVerified: true, RecoveryAudited: options.UseRecoverySlot,
		QuarantinedScheduledPrices: quarantined,
		SchemaVersionBefore:        manifest.Metadata.SchemaVersion, SchemaVersionAfter: schemaVersionAfter,
		RestoredEnabledGatewayKeyCount: len(restoredEnabledGatewayKeyIDs),
		RestoredEnabledGatewayKeyIDs:   restoredEnabledGatewayKeyIDs,
		ClusterIncarnation:             options.NewIncarnation,
		ClusterRole: func() string {
			if isHABackup {
				return string(replication.RolePrimary)
			}
			return ""
		}(),
	}, nil
}

func validateRestoreStage(
	ctx context.Context,
	cfg config.Config,
	stageData string,
	manifest backup.Manifest,
	purpose masterkey.KeySlotPurpose,
	factory kmsWrapperFactory,
) error {
	stageMetadata := filepath.Join(stageData, cfg.Storage.MetadataFile)
	if manifest.FormatVersion >= 2 {
		matches := func(state boltstore.PricingBackupState, err error) bool {
			return err == nil && state.StateSHA256 == manifest.PricingStateSHA256 &&
				state.PendingIntentSHA256 == manifest.PendingIntentSHA256 && state.PendingIntents == manifest.PendingIntents
		}
		if !matches(boltstore.ArchivedPricingBackupState(stageMetadata)) &&
			!matches(boltstore.LegacyPricingBackupState(stageMetadata)) {
			return errors.New("staged pricing state does not match backup manifest")
		}
	}
	open := boltstore.OpenForWholeFilePublish
	if manifest.FormatVersion == 5 {
		open = boltstore.OpenLocalCandidate
	}
	metadata, err := open(stageMetadata)
	if err != nil {
		return fmt.Errorf("open staged metadata: %w", err)
	}
	defer metadata.Close()
	if manifest.FormatVersion >= 2 {
		gate, gateErr := metadata.LedgerCompatibilityGate()
		if gateErr != nil || gate.FeatureEpoch != manifest.LedgerFeatureEpoch || gate.MinimumReaderVersion != manifest.MinimumLedgerReaderVersion {
			return errors.New("staged accounting compatibility state does not match backup manifest")
		}
	}
	var masterKey []byte
	if manifest.FormatVersion == 5 {
		masterKey, _, err = openLocalSlot(ctx, metadata, purpose, cfg.Storage.MasterKey.Local.PrimaryFile)
	} else if cfg.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots {
		descriptor, descriptorErr := metadata.KeySlotDescriptor(ctx)
		if descriptorErr != nil {
			return descriptorErr
		}
		if !descriptor.ProductionReady() || manifest.KeySlotDescriptorSHA256 == "" {
			return errors.New("staged Key Slot descriptor or backup descriptor digest is incomplete")
		}
		encodedDescriptor, encodeErr := json.Marshal(descriptor)
		if encodeErr != nil {
			return encodeErr
		}
		digest := sha256.Sum256(encodedDescriptor)
		if hex.EncodeToString(digest[:]) != manifest.KeySlotDescriptorSHA256 {
			return errors.New("staged Key Slot descriptor does not match the backup manifest")
		}
		if staticErr := validateDoctorKeySlots(ctx, cfg, metadata); staticErr != nil {
			return fmt.Errorf("validate staged Key Slots against target allowlist: %w", staticErr)
		}
		masterKey, err = unlockKMSMasterKey(ctx, cfg, metadata, purpose, factory)
	} else {
		masterKey, err = unlockMasterKey(ctx, cfg, metadata)
	}
	if err != nil {
		return err
	}
	fingerprint := sha256.Sum256(masterKey)
	configuredFingerprint := "sha256:" + hex.EncodeToString(fingerprint[:])
	if configuredFingerprint != manifest.MasterKeyFingerprint {
		clear(masterKey)
		return fmt.Errorf(
			"configured Master Key fingerprint %s does not match backup manifest fingerprint %s; configure the Master Key generation recorded for this backup (storage.master_key.file in file mode) and retry",
			fingerprintPrefix(configuredFingerprint), fingerprintPrefix(manifest.MasterKeyFingerprint),
		)
	}
	secretVault, err := vault.New(masterKey)
	if err != nil {
		clear(masterKey)
		return err
	}
	if err := verifyVaultKeyCheck(metadata, secretVault); err != nil {
		secretVault.Close()
		clear(masterKey)
		return fmt.Errorf("verify staged Vault: %w", err)
	}
	auditKey, err := loadAuditHMACKey(metadata, secretVault, masterKey)
	if err != nil {
		secretVault.Close()
		clear(masterKey)
		return err
	}
	ledgerKey, err := loadLedgerHMACKey(metadata, secretVault, masterKey)
	if err != nil {
		secretVault.Close()
		clear(masterKey)
		clear(auditKey)
		return err
	}
	// Open the restored projection's journal epoch here, while the staged tree
	// is still staged: the rename below publishes the database and its journal
	// together, so there is no window in which a data directory follows an
	// epoch whose file does not exist. Deferring it to the first start left
	// exactly that window, and `halro doctor` was right to call it a
	// divergence — which is how it was found.
	// Local still has to rewrite the descriptor and record the receipt.
	// Its final candidate verification creates the single new epoch.
	var journalErr error
	if manifest.FormatVersion != 5 {
		journalErr = attachStagedMetadataJournal(metadata, secretVault, masterKey)
	}
	secretVault.Close()
	clear(masterKey)
	if journalErr != nil {
		clear(auditKey)
		clear(ledgerKey)
		return journalErr
	}
	governanceKey, err := vault.DeriveGovernanceHMACKey(ledgerKey)
	if err != nil {
		clear(auditKey)
		clear(ledgerKey)
		return err
	}
	defer clear(governanceKey)
	auditLog, err := audit.Open(filepath.Join(stageData, "audit", "audit.log"), auditKey)
	clear(auditKey)
	if err != nil {
		return fmt.Errorf("verify staged Audit: %w", err)
	}
	defer auditLog.Close()
	if err := reconcileAuditCheckpoint(metadata, auditLog.Summary()); err != nil {
		return fmt.Errorf("verify staged Audit checkpoint: %w", err)
	}
	if recorder := kmsAuditRecorderFromContext(ctx); recorder != nil {
		if err := appendKMSProviderAuditAs(ctx, auditLog, metadata, recorder, "local_cli"); err != nil {
			return fmt.Errorf("append restore KMS provider Audit: %w", err)
		}
	}
	status := ledger.NewStatus()
	ledgerLog, err := ledger.OpenWithOptions(filepath.Join(stageData, "ledger", "ledger.wal"), status, ledger.Options{ChainKey: ledgerKey})
	if err != nil {
		clear(ledgerKey)
		return fmt.Errorf("open staged Ledger: %w", err)
	}
	chainHead, chainHash, chainVerified := ledgerLog.ChainHead()
	chainSequence, chainOffset := chainHead.Sequence, chainHead.Offset
	// The staged index is the restored instance's own: it is built here, while
	// the Ledger is replayed for verification anyway, so the restored instance
	// starts with its history already in place.
	stagedHistory, aggregate, err := openFreshHistory(filepath.Join(stageData, "history", "history.db"), ledgerKey)
	clear(ledgerKey)
	if err != nil {
		ledgerLog.Close()
		return fmt.Errorf("create staged usage history: %w", err)
	}
	defer stagedHistory.Close()
	stagedLedgerState := ledger.NewState()
	priceReferences := metadata.BeginPriceReferenceCheck()
	watermark, replayErr := ledgerLog.Replay(ledger.Watermark{}, func(record ledger.Record) error {
		if err := stagedLedgerState.Apply(record); err != nil {
			return err
		}
		if err := priceReferences.Observe(record); err != nil {
			return err
		}
		if err := aggregate.Apply(record); err != nil {
			return err
		}
		return aggregate.FlushIfFull()
	})
	closeErr := ledgerLog.Close()
	if err := errors.Join(replayErr, closeErr, aggregate.Flush()); err != nil {
		return fmt.Errorf("replay staged Ledger: %w", err)
	}
	if watermark != manifest.LedgerWatermark {
		return errors.New("staged Ledger watermark does not match backup manifest")
	}
	// The chain-head comparison runs against what OpenWithOptions's own tail
	// scan verified moments ago (MAC + hash-chain across the whole staged
	// file), not merely against the manifest's say-so: a restored archive
	// whose recorded head disagrees with the file it shipped with fails
	// restore rather than starting on unverified history.
	if manifest.LedgerChainVerified != chainVerified ||
		(chainVerified && (chainSequence != manifest.LedgerChainHeadSequence ||
			chainOffset != manifest.LedgerChainHeadOffset || chainHash != manifest.LedgerChainHeadHash)) {
		return errors.New("staged Ledger chain head does not match backup manifest")
	}
	if err := priceReferences.Finish(); err != nil {
		return fmt.Errorf("verify staged pricing references: %w", err)
	}
	if manifest.FormatVersion >= 3 {
		governanceLog, err := governance.Open(filepath.Join(stageData, "governance", "governance.journal"), governanceKey)
		if err != nil {
			return fmt.Errorf("open staged Governance Journal: %w", err)
		}
		state := governance.NewState()
		summary, replayErr := governanceLog.Replay(state.Apply)
		closeErr := governanceLog.Close()
		if err := errors.Join(replayErr, closeErr); err != nil {
			return fmt.Errorf("replay staged Governance Journal: %w", err)
		}
		if summary.Records != manifest.GovernanceSequence || summary.Bytes != manifest.GovernanceOffset || summary.LastHash != manifest.GovernanceHeadHash {
			return errors.New("staged Governance Journal head does not match backup manifest")
		}
	}
	exporter, err := usage.NewExporter(filepath.Join(stageData, "usage"))
	if err != nil {
		return err
	}
	if loaded, err := exporter.LoadManifest(); err == nil {
		if manifest.FormatVersion == 5 && loaded.SchemaVersion != manifest.UsageManifestVersion {
			return errors.New("Usage schema differs from Local archive manifest")
		}
		if err := exporter.Verify(stagedHistory); err != nil {
			return fmt.Errorf("verify staged Usage: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) || (manifest.FormatVersion == 5 && manifest.UsageManifestVersion != 0) {
		return fmt.Errorf("load staged Usage manifest: %w", err)
	}
	if purpose == masterkey.KeySlotRecovery && manifest.FormatVersion != 5 {
		if err := appendRecoveryRestoreAudit(ctx, metadata, auditLog, cfg.Storage.MasterKey.RecoverySlot); err != nil {
			return err
		}
	}
	if err := appendRestoreAudit(ctx, metadata, auditLog, manifest.BackupID); err != nil {
		return err
	}
	return nil
}

func fingerprintPrefix(value string) string {
	const visibleHexDigits = 12
	if !strings.HasPrefix(value, "sha256:") || len(value) <= len("sha256:")+visibleHexDigits {
		return value
	}
	return value[:len("sha256:")+visibleHexDigits] + "..."
}

func appendRecoveryRestoreAudit(ctx context.Context, store *boltstore.Store, log *audit.Log, slotID string) error {
	eventID, err := id.New("aud")
	if err != nil {
		return err
	}
	if _, err := log.Append(ctx, audit.Event{
		EventID: eventID, OccurredAt: time.Now().UTC(), ActorType: "local_cli",
		Action: "security.master_key.recovery_used", TargetType: "master_key_slot",
		TargetID: slotID, Outcome: "success", ReasonCode: "break_glass_restore",
	}); err != nil {
		return err
	}
	return checkpointAudit(store, log.Summary())
}

func appendRestoreAudit(ctx context.Context, store *boltstore.Store, log *audit.Log, backupID string) error {
	eventID, err := id.New("aud")
	if err != nil {
		return err
	}
	if _, err := log.Append(ctx, audit.Event{
		EventID: eventID, OccurredAt: time.Now().UTC(), ActorType: "local_cli",
		Action: "backup.restore", TargetType: "backup", TargetID: backupID, Outcome: "success",
	}); err != nil {
		return err
	}
	return checkpointAudit(store, log.Summary())
}

func reservePreviousDataPath(parent string) (string, error) {
	path, err := os.MkdirTemp(parent, ".halro-pre-restore-*")
	if err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil {
		return "", err
	}
	return path, nil
}

func createBackupSnapshot(
	ctx context.Context,
	cfg config.Config,
	configPath, outputPath string,
	backupKey []byte,
	metadata *boltstore.Store,
	masterFingerprint string,
	ledgerKey []byte,
	memberState *replication.MemberState,
	memberClusterKey []byte,
) (backup.Manifest, error) {
	status := ledger.NewStatus()
	var ledgerLog *ledger.Log
	var err error
	if memberState != nil {
		ledgerLog, err = ledger.OpenWithOptions(cfg.LedgerPath(), status, ledger.Options{ChainKey: ledgerKey, Replica: true, RequireExisting: true})
	} else {
		ledgerLog, err = ledger.Open(cfg.LedgerPath(), status)
	}
	if err != nil {
		return backup.Manifest{}, err
	}
	manifest, createErr := createBackupSnapshotWithLedger(
		ctx, cfg, configPath, outputPath, backupKey, metadata, masterFingerprint, ledgerLog, ledgerKey, memberState, memberClusterKey,
	)
	closeErr := ledgerLog.Close()
	return manifest, errors.Join(createErr, closeErr)
}

func createBackupSnapshotWithLedger(
	ctx context.Context,
	cfg config.Config,
	configPath, outputPath string,
	backupKey []byte,
	metadata *boltstore.Store,
	masterFingerprint string,
	ledgerLog *ledger.Log,
	ledgerKey []byte,
	memberState *replication.MemberState,
	memberClusterKey []byte,
) (backup.Manifest, error) {
	if err := ctx.Err(); err != nil {
		return backup.Manifest{}, err
	}
	if ledgerLog == nil {
		return backup.Manifest{}, errors.New("open Ledger is required for backup snapshot")
	}
	governanceKey, err := vault.DeriveGovernanceHMACKey(ledgerKey)
	if err != nil {
		return backup.Manifest{}, err
	}
	defer clear(governanceKey)
	var governanceLog *governance.Log
	if memberState != nil {
		governanceLog, err = governance.OpenWithOptions(cfg.GovernancePath(), governanceKey, governance.Options{Replica: true, RequireExisting: true})
	} else {
		governanceLog, err = governance.Open(cfg.GovernancePath(), governanceKey)
	}
	if err != nil {
		return backup.Manifest{}, fmt.Errorf("open Governance Journal for backup: %w", err)
	}
	if memberState != nil {
		if err := verifyGovernanceReplicaBackup(metadata, governanceLog, governanceKey); err != nil {
			governanceLog.Close()
			return backup.Manifest{}, fmt.Errorf("verify Governance Journal anchor for Replica backup: %w", err)
		}
	} else if _, err := restoreGovernanceState(metadata, governanceLog, governanceKey, nil); err != nil {
		governanceLog.Close()
		return backup.Manifest{}, fmt.Errorf("verify Governance Journal anchor for backup: %w", err)
	}
	governanceSummary, replayErr := governanceLog.Replay(func(record governance.Record) error { return record.Event.Validate() })
	governanceCloseErr := governanceLog.Close()
	if err := errors.Join(replayErr, governanceCloseErr); err != nil {
		return backup.Manifest{}, fmt.Errorf("verify Governance Journal for backup: %w", err)
	}
	staging, err := os.MkdirTemp(filepath.Dir(outputPath), ".halro-backup-stage-*")
	if err != nil {
		return backup.Manifest{}, err
	}
	defer os.RemoveAll(staging)
	if err := os.Chmod(staging, 0o700); err != nil {
		return backup.Manifest{}, err
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		configPath, err = snapshotLocalBackupConfig(cfg, configPath, staging)
		if err != nil {
			return backup.Manifest{}, err
		}
	}
	metadataSnapshot := filepath.Join(staging, "metadata.db")
	if err := os.MkdirAll(filepath.Dir(metadataSnapshot), 0o700); err != nil {
		return backup.Manifest{}, err
	}
	metadataInfo, err := metadata.Snapshot(metadataSnapshot)
	if err != nil {
		return backup.Manifest{}, err
	}
	// Copied after the snapshot, so the journal in the archive is at least as
	// long as the position the snapshot recorded. The other direction would be
	// a journal that cannot explain the database beside it.
	metadataJournalSnapshot := filepath.Join(staging, boltstore.MetadataJournalFileName)
	journalStaged := true
	if err := copyFileForBackup(metadata.MetadataJournalPath(), metadataJournalSnapshot); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return backup.Manifest{}, fmt.Errorf("stage metadata journal: %w", err)
		}
		// A data directory that has not started since the journal was
		// introduced has none yet, and the database is its own starting
		// projection. The manifest's zero epoch says so; inventing an empty
		// file would claim a chain that does not exist.
		journalStaged = false
	}
	pricingBackupState, err := metadata.PricingBackupState()
	if err != nil {
		return backup.Manifest{}, err
	}
	ledgerSnapshot := filepath.Join(staging, "ledger.wal")
	ledgerWatermark, err := ledgerLog.Snapshot(ledgerSnapshot)
	if err != nil {
		return backup.Manifest{}, err
	}
	// The sealed generations go with it. A backup of the active file alone
	// verifies perfectly and restores an installation whose balances begin at
	// whatever the last roll left behind — the worst shape a backup defect can
	// take, because nothing about the restored instance looks wrong.
	stagedSegments, err := ledgerLog.StageSegments(staging)
	if err != nil {
		return backup.Manifest{}, err
	}
	snapshotLog, err := ledger.OpenWithOptions(ledgerSnapshot, ledger.NewStatus(), ledger.Options{ChainKey: ledgerKey})
	if err != nil {
		return backup.Manifest{}, err
	}
	chainHead, chainHash, chainVerified := snapshotLog.ChainHead()
	chainSequence, chainOffset := chainHead.Sequence, chainHead.Offset
	// The archive is verified against the snapshot it ships, through a
	// scratch index in the staging directory: the instance's own history.db
	// may trail the snapshot, and is not archived — a restore rebuilds it.
	scratchHistory, ledgerAggregate, err := openFreshHistory(filepath.Join(staging, "history.db"), ledgerKey)
	if err != nil {
		snapshotLog.Close()
		return backup.Manifest{}, err
	}
	defer scratchHistory.Close()
	ledgerState := ledger.NewState()
	priceReferences := metadata.BeginPriceReferenceCheck()
	replayedWatermark, replayErr := snapshotLog.Replay(ledger.Watermark{}, func(record ledger.Record) error {
		if err := ledgerState.Apply(record); err != nil {
			return err
		}
		if err := priceReferences.Observe(record); err != nil {
			return err
		}
		if err := ledgerAggregate.Apply(record); err != nil {
			return err
		}
		return ledgerAggregate.FlushIfFull()
	})
	closeErr := snapshotLog.Close()
	if err := errors.Join(replayErr, closeErr, ledgerAggregate.Flush()); err != nil {
		return backup.Manifest{}, err
	}
	if replayedWatermark != ledgerWatermark {
		return backup.Manifest{}, errors.New("ledger snapshot watermark changed during replay")
	}
	if err := priceReferences.Finish(); err != nil {
		return backup.Manifest{}, fmt.Errorf("validate pricing references before backup: %w", err)
	}
	usageManifestVersion := 0
	descriptorDigest := ""
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots || cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		descriptor, err := metadata.KeySlotDescriptor(ctx)
		if err != nil {
			return backup.Manifest{}, err
		}
		if descriptor.MasterKeyFingerprint != masterFingerprint || !descriptor.ProductionReady() {
			return backup.Manifest{}, errors.New("backup Key Slot descriptor does not match the verified Master Key")
		}
		encodedDescriptor, err := json.Marshal(descriptor)
		if err != nil {
			return backup.Manifest{}, err
		}
		digest := sha256.Sum256(encodedDescriptor)
		descriptorDigest = hex.EncodeToString(digest[:])
	}
	var usageManifest *usage.Manifest
	exporter, err := usage.NewExporter(cfg.UsagePath())
	if err != nil {
		return backup.Manifest{}, err
	}
	if loaded, err := exporter.LoadManifest(); err == nil {
		if err := exporter.Verify(scratchHistory); err != nil {
			return backup.Manifest{}, fmt.Errorf("verify usage before backup: %w", err)
		}
		usageManifest = &loaded
		usageManifestVersion = loaded.SchemaVersion
	} else if !errors.Is(err, os.ErrNotExist) {
		return backup.Manifest{}, err
	}
	files := []backup.SourceFile{
		{ArchivePath: "config/config.yaml", LocalPath: configPath},
		{ArchivePath: "data/metadata.db", LocalPath: metadataSnapshot},

		{ArchivePath: "data/ledger/ledger.wal", LocalPath: ledgerSnapshot},
		{ArchivePath: "data/audit/audit.log", LocalPath: cfg.AuditPath()},
		{ArchivePath: "data/governance/governance.journal", LocalPath: cfg.GovernancePath()},
	}
	var clusterOptions backup.CreateOptions
	if memberState != nil {
		journal, err := replication.OpenExistingOrderingJournal(
			cfg.OrderingJournalPath(), memberClusterKey,
			memberState.ClusterID, memberState.Incarnation, memberState.DurableIndex, memberState.OrderingHeadMAC,
		)
		if err != nil {
			return backup.Manifest{}, err
		}
		cursors, cursorErr := journal.StoreCursorsThrough(memberState.AppliedIndex)
		closeErr := journal.Close()
		if err := errors.Join(cursorErr, closeErr); err != nil {
			return backup.Manifest{}, err
		}
		perStore := make(map[string]backup.StoreHead, 4)
		for store := replication.StoreLedger; store <= replication.StoreMetadata; store++ {
			cursor := cursors[store-replication.StoreLedger]
			perStore[replicationStoreName(store)] = backup.StoreHead{Generation: cursor.Generation, Sequence: cursor.Sequence}
		}
		files = append(files,
			backup.SourceFile{ArchivePath: "data/cluster/state.json", LocalPath: cfg.ReplicationStatePath()},
			backup.SourceFile{ArchivePath: "data/cluster/ordering.journal", LocalPath: cfg.OrderingJournalPath()},
		)
		metadataHead := perStore["metadata"]
		clusterOptions = backup.CreateOptions{
			ClusterID: memberState.ClusterID, ClusterIncarnation: memberState.Incarnation,
			SourceNodeID: memberState.NodeID, SourceRole: string(memberState.Role), Term: memberState.Term,
			AppliedIndex: memberState.AppliedIndex, MetadataJournalEpoch: metadataHead.Generation,
			MetadataJournalSequence: metadataHead.Sequence, PerStoreHead: perStore,
		}
	}
	if journalStaged {
		// The journal's current epoch (HA design §12.1). A restore does not
		// reuse it — restore is a whole-file publish and starts a fresh epoch —
		// but without it the archive cannot show that the metadata snapshot
		// sits at the position its manifest claims.
		files = append(files, backup.SourceFile{
			ArchivePath: "data/" + boltstore.MetadataJournalFileName, LocalPath: metadataJournalSnapshot,
		})
	}
	for _, name := range stagedSegments {
		files = append(files, backup.SourceFile{
			ArchivePath: "data/ledger/" + name, LocalPath: filepath.Join(staging, name),
		})
	}
	usageFiles, err := backupUsageFiles(cfg.UsagePath(), usageManifest)
	if err != nil {
		return backup.Manifest{}, err
	}
	files = append(files, usageFiles...)
	objectFiles, err := backupProviderObjectFiles(ctx, metadata, filepath.Join(cfg.Storage.DataDir, "provider-objects"), nil)
	if err != nil {
		return backup.Manifest{}, err
	}
	files = append(files, objectFiles...)
	createOptions := backup.CreateOptions{
		OutputPath: outputPath, BackupKey: backupKey, Files: files,
		Metadata: metadataInfo, LedgerWatermark: ledgerWatermark,
		LedgerChainHeadSequence: chainSequence, LedgerChainHeadOffset: chainOffset,
		LedgerChainHeadHash: chainHash, LedgerChainVerified: chainVerified,
		GovernanceSequence: governanceSummary.Records, GovernanceOffset: governanceSummary.Bytes,
		GovernanceHeadHash: governanceSummary.LastHash, GovernanceFormatVersion: 1,
		UsageManifestVersion: usageManifestVersion,
		LedgerFeatureEpoch:   metadataInfo.LedgerFeatureEpoch, MinimumLedgerReaderVersion: metadataInfo.MinimumLedgerReaderVersion,
		PricingStateSHA256: pricingBackupState.StateSHA256, PendingIntentSHA256: pricingBackupState.PendingIntentSHA256, PendingIntents: pricingBackupState.PendingIntents,
		MasterKeyFingerprint: masterFingerprint, Build: buildinfo.Current(),
		KeySlotDescriptorSHA256: descriptorDigest,
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		createOptions.Local, err = localBackupIdentity(ctx, metadata)
		if err != nil {
			return backup.Manifest{}, err
		}
	}
	createOptions.ClusterID = clusterOptions.ClusterID
	createOptions.ClusterIncarnation = clusterOptions.ClusterIncarnation
	createOptions.SourceNodeID = clusterOptions.SourceNodeID
	createOptions.SourceRole = clusterOptions.SourceRole
	createOptions.Term = clusterOptions.Term
	createOptions.AppliedIndex = clusterOptions.AppliedIndex
	createOptions.MetadataJournalEpoch = clusterOptions.MetadataJournalEpoch
	createOptions.MetadataJournalSequence = clusterOptions.MetadataJournalSequence
	createOptions.PerStoreHead = clusterOptions.PerStoreHead
	return backup.Create(createOptions)
}

func backupProviderObjectFiles(ctx context.Context, metadata *boltstore.Store, root string, verify *vault.Vault) ([]backup.SourceFile, error) {
	resources, err := metadata.ListProviderResources(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(resources))
	files := make([]backup.SourceFile, 0, len(resources))
	for _, resource := range resources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Both of them. A deferred response holds the request it has not made
		// yet as well as the answer once it has one, and a backup that took only
		// the answer would restore an install full of queued records naming a
		// request that is not in the archive — every one of which can only fail.
		for _, name := range []string{resource.ObjectPath, resource.InputObjectPath} {
			if name == "" {
				continue
			}
			if filepath.IsAbs(name) || filepath.Base(name) != name || filepath.Clean(name) != name {
				return nil, fmt.Errorf("provider resource %q has an unsafe object path", resource.ID)
			}
			if _, exists := seen[name]; exists {
				continue
			}
			localPath := filepath.Join(root, name)
			info, err := os.Lstat(localPath)
			if err != nil {
				return nil, fmt.Errorf("inspect provider resource object %q: %w", resource.ID, err)
			}
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("provider resource object %q is not a regular file", resource.ID)
			}
			seen[name] = struct{}{}
			files = append(files, backup.SourceFile{
				ArchivePath: "data/provider-objects/" + filepath.ToSlash(name),
				LocalPath:   localPath,
			})
		}
		if verify != nil {
			if err := gateway.VerifyResourceObjects(root, verify, resource); err != nil {
				return nil, fmt.Errorf("cannot authenticate provider objects for %q: %w", resource.ID, err)
			}
		}
	}
	return files, nil
}

func backupUsageFiles(root string, manifest *usage.Manifest) ([]backup.SourceFile, error) {
	if manifest == nil {
		return nil, nil
	}
	relativePaths := []string{"manifest.json"}
	for _, entry := range manifest.Files {
		relativePaths = append(relativePaths, entry.Path)
	}
	files := make([]backup.SourceFile, 0, len(relativePaths))
	for _, relative := range relativePaths {
		if relative == "" || filepath.IsAbs(relative) {
			return nil, errors.New("usage manifest contains an unsafe path")
		}
		clean := filepath.Clean(filepath.FromSlash(relative))
		if clean != filepath.FromSlash(relative) || clean == ".." ||
			strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
			return nil, errors.New("usage manifest path escapes usage directory")
		}
		localPath := filepath.Join(root, clean)
		info, err := os.Lstat(localPath)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("usage backup source is not regular file %q", localPath)
		}
		files = append(files, backup.SourceFile{
			ArchivePath: "data/usage/" + filepath.ToSlash(clean),
			LocalPath:   localPath,
		})
	}
	return files, nil
}

func pointerTo[T any](value T) *T { return &value }

func appendBackupAudit(
	ctx context.Context,
	store *boltstore.Store,
	log *audit.Log,
	outcome, reason string,
) error {
	eventID, err := id.New("aud")
	if err != nil {
		return err
	}
	_, err = log.Append(ctx, audit.Event{
		EventID: eventID, OccurredAt: time.Now().UTC(), ActorType: "local_cli",
		Action: "backup.create", TargetType: "gateway", TargetID: "local",
		Outcome: outcome, ReasonCode: reason,
	})
	if err != nil {
		return err
	}
	return checkpointAudit(store, log.Summary())
}

func pathWithin(candidate, directory string) bool {
	relative, err := filepath.Rel(filepath.Clean(directory), filepath.Clean(candidate))
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))
}

// copyFileForBackup stages one file into the archive's staging directory.
//
// It copies rather than referencing the live path because the staging
// directory is what the archive is built from, and a file that changed between
// staging and archiving would produce a manifest describing bytes the archive
// does not contain.
func copyFileForBackup(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// attachStagedMetadataJournal publishes the next journal epoch into a staged
// data directory.
//
// The staged store records nothing — it is how the next projection is built,
// not an operation inside one — but the attach itself writes the epoch and the
// applied sequence on the raw transaction, and creates the file. Both travel
// with the rename.
func attachStagedMetadataJournal(store *boltstore.Store, secretVault *vault.Vault, masterKey []byte) error {
	if _, err := attachMetadataJournal(store, secretVault, masterKey, "backup restore"); err != nil {
		return fmt.Errorf("publish the restored metadata journal epoch: %w", err)
	}
	return nil
}

// A missing scheduled backup mount must never silently start a new key generation.
func createBackupKey(cfg config.Config, configPath, output, path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("--create-key requires an absolute --key-file outside the instance and backup directories")
	}
	if err := keypath.Outside(path, ".", filepath.Dir(configPath), cfg.Storage.DataDir, filepath.Dir(output)); err != nil {
		return err
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal && keypath.Outside(path, filepath.Dir(cfg.Storage.MasterKey.Local.PrimaryFile)) != nil {
		return errors.New("choose a separate directory for the backup key and Primary")
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeFile {
		if err := keypath.Outside(path, filepath.Dir(cfg.Storage.MasterKey.File)); err != nil {
			return errors.New("choose a separate directory for the backup key and master key")
		}
	}
	if _, err := os.Lstat(output); !errors.Is(err, os.ErrNotExist) {
		return errors.New("choose an unused backup output path")
	}
	var key [32]byte
	defer clear(key[:])
	if _, err := rand.Read(key[:]); err != nil {
		return err
	}
	return keypath.Create(path, key[:])
}

// The archive describes the source, not the reader version required by
// the destination. Never replace an unknown or newer projection in place.
// An empty directory remains a valid disaster recovery destination.
func checkRestoreTarget(cfg config.Config) error {
	if err := lock.RejectLocal(cfg.Storage.DataDir); err != nil {
		return err
	}
	info, err := os.Lstat(cfg.MetadataPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("invalid restore target metadata: restore to an empty directory")
	}
	s, err := boltstore.OpenVaultCheck(cfg.MetadataPath())
	if err != nil {
		return fmt.Errorf("cannot verify target metadata version: preserve the original and restore to an empty directory: %w", err)
	}
	return s.Close()
}

// The live data lock is held. Normal writers briefly take this sibling guard
// before creating data. Keep it across both renames, rollback and parent sync.
func lockRestorePublication(ctx context.Context, cfg config.Config, fingerprint string) (*lock.Lock, error) {
	publication, err := lock.AcquireInitialization(cfg.Storage.DataDir)
	if err != nil {
		return nil, fmt.Errorf("lock restore publication: %w", err)
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeFile {
		// An offline rotation can complete while the archive is being staged.
		key, err := unlockMasterKey(ctx, cfg)
		if err != nil {
			publication.Close()
			return nil, err
		}
		current := keyFingerprint(key)
		clear(key)
		if current != fingerprint {
			publication.Close()
			return nil, errors.New("master key changed during restore; check the active key generation and retry")
		}
	}
	return publication, nil
}
