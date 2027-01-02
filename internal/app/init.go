package app

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/akz142857/Halro/internal/audit"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/ledger"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/vault"
)

type InitializationState string

const (
	InitializationEmpty        InitializationState = "empty"
	InitializationSystemReady  InitializationState = "system_ready"
	InitializationInconsistent InitializationState = "inconsistent"
)

// InspectInitialization distinguishes a new instance from an initialized one
// without modifying state or initializing a KMS Adapter. Key-Slot mode opens
// metadata read-only so file presence alone can never imply production-ready.
func InspectInitialization(cfg config.Config) (InitializationState, error) {
	if err := lock.CheckPublication(cfg.Storage.DataDir); err != nil {
		return InitializationInconsistent, err
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		if _, err := os.Lstat(cfg.Storage.DataDir); os.IsNotExist(err) {
			return InitializationEmpty, nil
		}
		l, err := acquireConfiguredLock(cfg)
		if err != nil {
			return InitializationInconsistent, err
		}
		defer l.Close()
		if _, err := inspectLocal(context.Background(), cfg, false); err != nil {
			return InitializationInconsistent, err
		}
		return InitializationSystemReady, nil
	}
	if err := lock.RejectLocal(cfg.Storage.DataDir); err != nil {
		return InitializationInconsistent, err
	}
	masterKeyExists := false
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeFile {
		keyStore, err := fileMasterKeyStore(cfg)
		if err != nil {
			return InitializationInconsistent, err
		}
		masterKeyExists, err = keyStore.Exists(context.Background())
		if err != nil {
			return InitializationInconsistent, err
		}
	} else if cfg.Storage.MasterKey.Mode != config.MasterKeyModeKeySlots {
		return InitializationInconsistent, errors.New("unsupported Master Key mode")
	}
	metadataExists, err := pathExists(cfg.MetadataPath())
	if err != nil {
		return InitializationInconsistent, err
	}
	ledgerExists, err := pathExists(cfg.LedgerPath())
	if err != nil {
		return InitializationInconsistent, err
	}
	auditExists, err := pathExists(cfg.AuditPath())
	if err != nil {
		return InitializationInconsistent, err
	}
	rootExists := masterKeyExists
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots {
		rootExists = metadataExists
	}
	if rootExists && metadataExists && ledgerExists && auditExists {
		if cfg.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots {
			metadata, err := boltstore.OpenKeySlotMetadata(cfg.MetadataPath())
			if err != nil {
				return InitializationInconsistent, nil
			}
			descriptor, descriptorErr := metadata.KeySlotDescriptor(context.Background())
			keyring, keyringErr := metadata.VaultKeyring()
			_, keyCheckErr := metadata.VaultKeyCheck()
			_, auditEnvelopeErr := metadata.AuditHMACEnvelope()
			_, auditCheckpointErr := metadata.AuditCheckpoint()
			closeErr := metadata.Close()
			if descriptorErr != nil || keyringErr != nil || keyCheckErr != nil || auditEnvelopeErr != nil || auditCheckpointErr != nil || closeErr != nil ||
				!descriptor.ProductionReady() || keyring.ActiveFingerprint != descriptor.MasterKeyFingerprint {
				return InitializationInconsistent, nil
			}
		}
		return InitializationSystemReady, nil
	}
	if rootExists || metadataExists || ledgerExists || auditExists {
		return InitializationInconsistent, nil
	}
	entries, err := os.ReadDir(cfg.Storage.DataDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return InitializationInconsistent, fmt.Errorf("inspect data directory: %w", err)
	}
	for _, entry := range entries {
		if entry.Name() != ".halro.lock" {
			return InitializationInconsistent, nil
		}
	}
	return InitializationEmpty, nil
}

// InitializeIfNeeded initializes only a provably empty instance. Partial state
// is never repaired or overwritten automatically.
func InitializeIfNeeded(cfg config.Config) (bool, error) {
	state, err := InspectInitialization(cfg)
	if err != nil {
		return false, err
	}
	switch state {
	case InitializationSystemReady:
		return false, nil
	case InitializationInconsistent:
		return false, errors.New("Halro initialization is incomplete; restore the matching master key and data directory or move the partial state aside")
	case InitializationEmpty:
		if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
			return false, errLocalInit
		}
		if keypath.Managed(cfg.Storage.MasterKey.File) {
			return false, missingManagedState
		}
		if cfg.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots {
			return false, errors.New("empty key_slots instance requires explicit offline `halro init`; automatic Runtime initialization is disabled")
		}
		if err := Initialize(cfg); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, fmt.Errorf("unknown initialization state %q", state)
	}
}

// InitializeExplicitIfNeeded is the idempotent form used by an explicit
// operator command. Unlike the runtime convenience path above, it may
// initialize an empty key_slots instance because the operator deliberately
// invoked `halro init` and the configured KMS is available to that process.
func InitializeExplicitIfNeeded(cfg config.Config) (bool, error) {
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		_, err := InitializeLocal(context.Background(), cfg, "", "", true)
		return false, err
	}
	state, err := InspectInitialization(cfg)
	if err != nil {
		return false, err
	}
	switch state {
	case InitializationSystemReady:
		if cfg.Storage.MasterKey.Mode == config.MasterKeyModeFile {
			guard, err := lock.AcquireExistingReadOnly(cfg.Storage.DataDir)
			if err != nil {
				return false, fmt.Errorf("verify existing instance offline: %w", err)
			}
			defer guard.Close()
			return false, verifyFileBinding(context.Background(), cfg)
		}
		return false, nil
	case InitializationInconsistent:
		return false, errors.New("Halro initialization is incomplete; restore the matching master key and data directory or move the partial state aside")
	case InitializationEmpty:
		if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
			return false, errLocalInit
		}
		if keypath.Managed(cfg.Storage.MasterKey.File) {
			return false, missingManagedState
		}
		if err := Initialize(cfg); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, fmt.Errorf("unknown initialization state %q", state)
	}
}

var missingManagedState = errors.New("managed instance has neither key nor data; check mounts and restore the original files, or use halro init without --if-needed only for a verified empty installation")

// The caller holds the data lock or exclusively owns a staged installation.
func verifyFileBinding(ctx context.Context, cfg config.Config) error {
	metadata, err := boltstore.OpenVaultCheck(cfg.MetadataPath())
	if err != nil {
		return err
	}
	key, err := unlockMasterKey(ctx, cfg)
	if err == nil {
		err = (vaultCandidateVerifier{store: metadata}).VerifyCandidate(ctx, key)
		clear(key)
	}
	return errors.Join(err, metadata.Close())
}

// Maintenance must never manufacture a missing volume. Recheck under the
// writer lock before opening any store capable of creating missing files.
func acquireMaintenanceLock(cfg config.Config) (*lock.Lock, error) {
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		return acquireConfiguredLock(cfg)
	}
	if cfg.Storage.MasterKey.Mode != config.MasterKeyModeFile {
		return lock.Acquire(cfg.Storage.DataDir)
	}
	check := func() error {
		state, err := InspectInitialization(cfg)
		if err != nil {
			return err
		}
		if state != InitializationSystemReady {
			return errors.New("incomplete file storage; check working directory, data volume and master key mount")
		}
		return nil
	}
	if err := check(); err != nil {
		return nil, err
	}
	guard, err := lock.Acquire(cfg.Storage.DataDir)
	if err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		guard.Close()
		return nil, err
	}
	return guard, nil
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("inspect %s: %w", path, err)
}

const (
	vaultKeyCheckID        = "system:key-check"
	vaultKeyCheckProvider  = "system"
	vaultKeyCheckAudience  = "halro:metadata"
	vaultKeyCheckPlaintext = "halro-key-check-v1"
)

func Initialize(cfg config.Config) error {
	switch cfg.Storage.MasterKey.Mode {
	case config.MasterKeyModeLocal:
		return errLocalInit
	case config.MasterKeyModeFile:
		if keypath.Managed(cfg.Storage.MasterKey.File) {
			guard, err := lock.AcquireInitialization(cfg.Storage.DataDir)
			if err != nil {
				return err
			}
			defer guard.Close()
			state, err := InspectInitialization(cfg)
			if err != nil {
				return err
			}
			if state != InitializationEmpty {
				return errors.New("managed initialization requires empty storage and a missing key")
			}
			if err := keypath.Outside(cfg.Storage.MasterKey.File, ".", cfg.Storage.DataDir); err != nil {
				return err
			}
			return publishManaged(cfg)
		}
		return initializeFile(cfg)
	case config.MasterKeyModeKeySlots:
		return initializeKMS(context.Background(), cfg, kmsInitializationOptions{})
	default:
		return errors.New("unsupported Master Key mode")
	}
}

func initializeFile(cfg config.Config) error {
	dataLock, err := lock.Acquire(cfg.Storage.DataDir)
	if err != nil {
		return err
	}
	defer dataLock.Close()

	// Explicit init must not write a replacement key against an existing
	// volume when its original secret mount has disappeared.
	state, err := InspectInitialization(cfg)
	if err != nil {
		return err
	}
	if state != InitializationEmpty {
		return errors.New("refusing file initialization: existing or incomplete instance; check data and key mounts, use serve for an initialized instance")
	}
	keyStore, err := fileMasterKeyStore(cfg)
	if err != nil {
		return err
	}
	if err := keyStore.Initialize(context.Background()); err != nil {
		return err
	}
	metadata, err := boltstore.Open(cfg.MetadataPath())
	if err != nil {
		return fmt.Errorf("initialize metadata: %w", err)
	}
	masterKey, err := keyStore.Unlock(context.Background())
	if err != nil {
		metadata.Close()
		return err
	}
	return initializeVault(cfg, metadata, masterKey, nil)
}

// initializeVault takes ownership of the store and key buffer. Local setup
// runs its slot transitions on the same journal before the stage can publish.
func initializeVault(cfg config.Config, metadata *boltstore.Store, masterKey []byte, setup func(*audit.Log) error) error {
	auditKey, err := vault.DeriveAuditHMACKey(masterKey)
	if err != nil {
		clear(masterKey)
		metadata.Close()
		return err
	}
	ledgerKey, err := vault.DeriveLedgerHMACKey(masterKey)
	if err != nil {
		clear(masterKey)
		clear(auditKey)
		metadata.Close()
		return err
	}
	// Derived here, beside the other two, because the Master Key is cleared as
	// soon as the Vault is built below.
	journalKey, err := vault.DeriveMetadataJournalHMACKey(masterKey)
	if err != nil {
		clear(masterKey)
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return err
	}
	masterKeyFingerprint := keyFingerprint(masterKey)
	secretVault, err := vault.New(masterKey)
	clear(masterKey)
	if err != nil {
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return err
	}
	envelope, err := secretVault.EncryptCredential(
		vaultKeyCheckID,
		vaultKeyCheckProvider,
		vaultKeyCheckAudience,
		[]byte(vaultKeyCheckPlaintext),
	)
	if err != nil {
		secretVault.Close()
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("create vault key check: %w", err)
	}
	auditEnvelope, err := encryptAuditHMACKey(secretVault, auditKey)
	if err != nil {
		secretVault.Close()
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("protect audit HMAC key: %w", err)
	}
	ledgerEnvelope, err := encryptLedgerHMACKey(secretVault, ledgerKey)
	if err != nil {
		secretVault.Close()
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("protect ledger HMAC key: %w", err)
	}
	journalEnvelope, err := encryptMetadataJournalHMACKey(secretVault, journalKey)
	secretVault.Close()
	if err != nil {
		clear(journalKey)
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("protect metadata journal HMAC key: %w", err)
	}
	// The journal is attached before the first recorded write, and the database
	// as it stands — schema created, migrations run, nothing else — becomes
	// epoch 1's starting projection. Everything below this line is an operation
	// inside that epoch and is recorded.
	_, err = metadata.AttachMetadataJournal(journalKey, "initialize")
	clear(journalKey)
	if err != nil {
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("attach metadata journal: %w", err)
	}
	if err := metadata.PutMetadataJournalHMACEnvelope(journalEnvelope); err != nil {
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("store metadata journal HMAC envelope: %w", err)
	}
	if err := metadata.PutVaultKeyCheck(envelope); err != nil {
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("store vault key check: %w", err)
	}
	if err := metadata.PutAuditHMACEnvelope(auditEnvelope); err != nil {
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("store audit HMAC envelope: %w", err)
	}
	if err := metadata.PutLedgerHMACEnvelope(ledgerEnvelope); err != nil {
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("store ledger HMAC envelope: %w", err)
	}
	if err := metadata.PutVaultKeyring(boltstore.VaultKeyring{
		FormatVersion: 1, ActiveKeyVersion: 1, ActiveFingerprint: masterKeyFingerprint,
	}); err != nil {
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("store vault keyring: %w", err)
	}
	if err := metadata.PutAuditCheckpoint(boltstore.AuditCheckpoint{}); err != nil {
		clear(auditKey)
		clear(ledgerKey)
		metadata.Close()
		return fmt.Errorf("store initial audit checkpoint: %w", err)
	}
	ledgerLog, ledgerErr := ledger.OpenWithOptions(cfg.LedgerPath(), ledger.NewStatus(), ledger.Options{ChainKey: ledgerKey})
	clear(ledgerKey)
	auditLog, auditErr := audit.Open(cfg.AuditPath(), auditKey)
	clear(auditKey)
	if setup != nil && ledgerErr == nil && auditErr == nil {
		auditErr = setup(auditLog)
	}
	return errors.Join(ledgerErr, func() error {
		if ledgerLog != nil {
			return ledgerLog.Close()
		}
		return nil
	}(), auditErr, func() error {
		if auditLog != nil {
			return auditLog.Close()
		}
		return nil
	}(), metadata.Close())
}
