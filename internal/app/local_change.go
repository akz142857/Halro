package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/akz142857/Halro/internal/audit"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/governance"
	"github.com/akz142857/Halro/internal/id"
	"github.com/akz142857/Halro/internal/masterkey"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/vault"
)

func (j *localJob) inspectSource(ctx context.Context, request string, state *LocalInitialization) (LocalOperationResult, bool, error) {
	var empty LocalOperationResult
	if j.kind == localMigrate && lock.RejectLocal(j.src.Storage.DataDir) == nil {
		plan, err := inspectMigration(ctx, j.src, j.dst.Storage.MasterKey.Local.PrimaryFile, j.recovery, j.source, j.target)
		state.InstanceID, state.KeyVersion = plan.InstanceID, plan.KeyVersion
		return empty, false, err
	}
	if err := checkLocalLayout(j.dst); err != nil {
		return empty, false, err
	}
	s, err := boltstore.OpenLocal(j.dst.MetadataPath(), true)
	if err != nil {
		return empty, false, err
	}
	defer s.Close()
	if err := s.CheckCustodyProjection(); err != nil {
		return empty, false, err
	}
	all, err := readReceipts(s)
	if err != nil {
		return empty, false, err
	}
	if previous, ok := all[j.id]; ok {
		if previous.Request == "" {
			return empty, false, errors.New("operation ID belongs to a displaced generation: verify current state before using a new ID")
		}
		if previous.Request != request {
			return empty, false, errors.New("operation ID already used with a different request")
		}
		key, _, err := openLocalSlot(ctx, s, masterkey.KeySlotPrimary, j.dst.Storage.MasterKey.Local.PrimaryFile)
		defer clear(key)
		if err != nil {
			return empty, false, err
		}
		if err := verifyCustodySnapshot(ctx, j.dst, s, key); err != nil {
			return empty, false, err
		}
		return previous.Result, true, nil
	}
	if j.kind == localMigrate {
		return empty, false, errors.New("already Local: use the target configuration or retry the original operation ID")
	}
	if err := checkCustodyIntents(ctx, s); err != nil {
		return empty, false, err
	}
	if j.archive != nil {
		// An ID alone cannot establish ownership of the destination. Use
		// only explicitly supplied material, never a key path from the archive.
		key, current, err := j.sourceKey(ctx, s)
		defer clear(key)
		if err != nil || current.InstanceID != j.archive.manifest.Local.InstanceID {
			return empty, false, errors.New("cannot authenticate the same Local instance at destination: restore into a new empty directory")
		}
		if err := verifyCustodySnapshot(ctx, j.dst, s, key); err != nil {
			return empty, false, fmt.Errorf("preserve destination and restore into an empty directory: %w", err)
		}
		j.displaced = all
		*state = current
		return empty, false, nil
	}
	key, st, err := j.sourceKey(ctx, s)
	if err != nil {
		return empty, false, err
	}
	defer clear(key)
	*state = st
	if err := verifyCustodySnapshot(ctx, j.src, s, key); err != nil {
		return empty, false, err
	}
	if j.kind == localRotate {
		if err := refuseRotationWithRetainedCiphertext(j.src); err != nil {
			if errors.Is(err, errRetainedVaultCiphertext) {
				return empty, false, fmt.Errorf("%w: resolve retained failures and provider objects before Local rotation", errRetainedVaultCiphertext)
			}
			return empty, false, err
		}
	}
	return empty, false, nil
}

func (j *localJob) sourceKey(ctx context.Context, s *boltstore.Store) ([]byte, LocalInitialization, error) {
	if j.kind == localMigrate {
		key, err := checkMigrationKeys(ctx, nil, j.src.Storage.MasterKey.File, j.dst.Storage.MasterKey.Local.PrimaryFile, j.recovery, j.dst.Storage.DataDir, j.source, j.target)
		return key, LocalInitialization{}, err
	}
	if j.kind == localRescue || j.kind == localRestoreRescue {
		return openLocalSlot(ctx, s, masterkey.KeySlotRecovery, j.recovery)
	}
	primary := j.dst.Storage.MasterKey.Local.PrimaryFile
	if j.kind == localPrimary {
		primary = j.src.Storage.MasterKey.Local.PrimaryFile
	}
	key, st, err := openLocalSlot(ctx, s, masterkey.KeySlotPrimary, primary)
	if err != nil {
		return nil, st, err
	}
	if j.kind == localRotate || j.kind == localPrimary {
		recovery, _, err := openLocalSlot(ctx, s, masterkey.KeySlotRecovery, j.recovery)
		defer clear(recovery)
		if err != nil || subtle.ConstantTimeCompare(key, recovery) != 1 {
			clear(key)
			return nil, st, errors.New("Recovery does not verify this generation")
		}
	}
	return key, st, nil
}

func (j *localJob) prepare(ctx context.Context, stage string, intent *localIntent, out *LocalOperationResult) error {
	cfg := j.dst
	cfg.Storage.DataDir = stage
	if j.archive != nil {
		if err := j.extractLocal(ctx, cfg); err != nil {
			return err
		}
	} else {
		if err := copyCustodySource(ctx, j.src.Storage.DataDir, stage); err != nil {
			return err
		}
	}
	if err := stageLocalMarkers(stage); err != nil {
		return err
	}
	if err := j.mutateCandidate(ctx, cfg, intent.Request, out); err != nil {
		return err
	}
	if err := callRotationHook(j.hook, "after_compaction"); err != nil {
		return err
	}
	return j.verifyCandidate(ctx, cfg, intent)
}

func copyCustodySource(ctx context.Context, root, dst string) error {
	return filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		switch rel {
		case ".":
			return nil
		case ".halro.lock":
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		case lock.LocalMarker:
			return nil
		}
		target := filepath.Join(dst, rel)
		if e.IsDir() {
			return os.Mkdir(target, 0700)
		}
		if !e.Type().IsRegular() {
			return errors.New("cannot stage a linked data file")
		}
		return copyFileForBackup(path, target)
	})
}

func stageLocalMarkers(stage string) error {
	if err := os.Mkdir(filepath.Join(stage, ".halro.lock"), 0700); err != nil {
		return err
	}
	for _, name := range []string{".halro.lock/local-v1", lock.LocalMarker} {
		f, err := os.OpenFile(filepath.Join(stage, name), os.O_WRONLY|os.O_EXCL|os.O_CREATE, 0600)
		if err != nil {
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func (j *localJob) mutateCandidate(ctx context.Context, cfg config.Config, request string, out *LocalOperationResult) (retErr error) {
	var s *boltstore.Store
	var err error
	if j.kind == localMigrate {
		s, err = boltstore.OpenForWholeFilePublish(cfg.MetadataPath())
	} else {
		s, err = boltstore.OpenLocalCandidate(cfg.MetadataPath())
	}
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, s.Close()) }()
	key, _, err := j.sourceKey(ctx, s)
	if err != nil {
		return err
	}
	defer clear(key)
	if j.archive == nil {
		if err := verifyCustodySnapshot(ctx, cfg, s, key); err != nil {
			return err
		}
	}
	instance, err := s.CustodyInstanceID()
	if j.kind == localMigrate && errors.Is(err, boltstore.ErrNotFound) {
		instance, err = id.New("ins")
		if err == nil {
			instance, err = s.SeedInstanceID(instance)
		}
	}
	if err != nil || !instanceIDFormat.MatchString(instance) {
		return errors.New("invalid instance identity")
	}
	k, err := s.VaultKeyring()
	if err != nil || k.ActiveFingerprint != keyFingerprint(key) || len(k.RecoveryEnvelope) != 0 {
		return errors.New("inconsistent source keyring")
	}
	k.PreviousFingerprint = ""
	oldVault, err := vault.New(key)
	if err != nil {
		return err
	}
	defer oldVault.Close()
	auditKey, err := loadAuditHMACKey(s, oldVault, key)
	if err != nil {
		return err
	}
	defer clear(auditKey)
	ledgerKey, err := loadLedgerHMACKey(s, oldVault, key)
	if err != nil {
		return err
	}
	defer clear(ledgerKey)
	var d masterkey.KeySlotDescriptor
	if j.kind != localMigrate {
		d, err = s.KeySlotDescriptor(ctx)
		if err != nil {
			return err
		}
	}
	previousRevision := d.Revision
	if j.kind == localRotate {
		if k.ActiveKeyVersion == ^uint64(0) {
			return errors.New("DEK version exhausted")
		}
		next := make([]byte, vault.MasterKeySize)
		defer clear(next)
		if _, err := rand.Read(next); err != nil {
			return err
		}
		k.ActiveKeyVersion++
		k.ActiveFingerprint = keyFingerprint(next)
		if err := rotateLocalProjection(s, oldVault, key, next, auditKey, ledgerKey, k); err != nil {
			return err
		}
		key = next
	}
	if j.kind == localRescue {
		if err := s.InvalidateAdminAuthenticationForRestore(ctx); err != nil {
			return err
		}
	}
	if j.archive != nil {
		if err := j.restoreState(ctx, s, out); err != nil {
			return err
		}
	}
	if j.kind != localRestore {
		d, err = j.wrap(ctx, d, instance, k, key)
		if err != nil {
			return err
		}
	}
	out.InstanceID, out.KeyVersion, out.Generation, out.Revision = instance, k.ActiveKeyVersion, d.ActiveGeneration, d.Revision
	history, err := readReceipts(s)
	if err != nil {
		return err
	}
	if _, exists := history[j.id]; exists {
		return errors.New("operation already present in source snapshot")
	}
	// An in-place restore can roll the receipt history back as well as
	// the data. Retain only an ID reservation for displaced operations:
	// replaying them would mutate the restored state, and their old success
	// results no longer describe this timeline.
	for id, prior := range j.displaced {
		if restored, ok := history[id]; !ok || restored.Request != prior.Request {
			history[id] = localReceipt{}
		}
	}
	history[j.id] = localReceipt{request, *out}
	raw, err := json.Marshal(history)
	if err != nil {
		return err
	}
	digest, err := localDigestWithHistory(s, instance, d, k, raw)
	if err != nil {
		return err
	}
	v, err := vault.New(key)
	if err != nil {
		return err
	}
	defer v.Close()
	seal, err := v.EncryptCredential(localSealID, vaultKeyCheckProvider, vaultKeyCheckAudience, digest)
	if err != nil {
		return err
	}
	if err := s.SealLocalCandidate(d, k, raw, seal); err != nil {
		return err
	}
	if err := verifyRotatedMetadata(ctx, s, v, nil, key, auditKey, ledgerKey, false); err != nil {
		return err
	}
	if err := appendLocalAudit(ctx, cfg, s, auditKey, out, previousRevision); err != nil {
		return err
	}
	// Never publish old wrapped slots or credentials left on freelist pages.
	compact, err := newMetadataStagePath(cfg.Storage.DataDir, "custody")
	if err != nil {
		return err
	}
	if err := s.CompactSnapshot(compact); err != nil {
		return err
	}
	if err := s.Close(); err != nil {
		return err
	}
	return os.Rename(compact, cfg.MetadataPath())
}

func rotateLocalProjection(s *boltstore.Store, old *vault.Vault, prior, next, auditKey, ledgerKey []byte, k boltstore.VaultKeyring) error {
	v, err := vault.New(next)
	if err != nil {
		return err
	}
	defer v.Close()
	journal, err := loadMetadataJournalHMACKey(s, old, prior)
	if err != nil {
		return err
	}
	defer clear(journal)
	rewrite := vaultTransforms(old, v)
	rewrite.Keyring = k
	rewrite.VaultKeyCheck, err = v.EncryptCredential(vaultKeyCheckID, vaultKeyCheckProvider, vaultKeyCheckAudience, []byte(vaultKeyCheckPlaintext))
	if err != nil {
		return err
	}
	rewrite.AuditHMACEnvelope, err = encryptAuditHMACKey(v, auditKey)
	if err != nil {
		return err
	}
	rewrite.LedgerHMACEnvelope, err = encryptLedgerHMACKey(v, ledgerKey)
	if err != nil {
		return err
	}
	rewrite.MetadataJournalHMACEnvelope, err = encryptMetadataJournalHMACKey(v, journal)
	if err != nil {
		return err
	}
	return s.RewriteLocalCandidate(rewrite)
}

func (j *localJob) wrap(ctx context.Context, d masterkey.KeySlotDescriptor, instance string, k boltstore.VaultKeyring, dek []byte) (masterkey.KeySlotDescriptor, error) {
	now := time.Now().UTC()
	if j.kind == localMigrate {
		var err error
		d, err = masterkey.NewKeySlotDescriptor(k.ActiveFingerprint)
		if err != nil {
			return d, err
		}
		d.Slots = []masterkey.KeySlot{{Purpose: masterkey.KeySlotPrimary}, {Purpose: masterkey.KeySlotRecovery}}
	} else {
		if d.Revision == ^uint64(0) || (j.kind == localRotate && d.ActiveGeneration == ^uint64(0)) {
			return d, errors.New("Local custody version exhausted")
		}
		d.Revision++
		if j.kind == localRotate {
			d.ActiveGeneration++
			d.MasterKeyFingerprint = k.ActiveFingerprint
		}
	}
	b := masterkey.LocalBinding{InstanceID: instance, KeyVersion: k.ActiveKeyVersion, Generation: d.ActiveGeneration}
	for i, slot := range d.Slots {
		if j.kind != localMigrate && j.kind != localRotate && ((j.kind == localRecovery) != (slot.Purpose == masterkey.KeySlotRecovery)) {
			continue
		}
		path := j.dst.Storage.MasterKey.Local.PrimaryFile
		if slot.Purpose == masterkey.KeySlotRecovery {
			path = j.recovery
		}
		if j.kind != localMigrate && j.kind != localRotate {
			prior, err := (masterkey.LocalUnwrapper{Binding: b, Purpose: slot.Purpose, Path: path}).Unwrap(ctx, slot)
			clear(prior)
			if err == nil {
				return d, errors.New("replacement must differ from the current wrapping key")
			}
		}
		if slot.Revision == ^uint64(0) {
			return d, errors.New("Local slot revision exhausted")
		}
		wrapping, err := masterkey.LoadLocalKey(path)
		if err != nil {
			return d, err
		}
		// Check the bytes actually passed to Wrap. Re-reading the path
		// before publication alone would miss a transient remount.
		if sha256.Sum256(wrapping) != j.wrappingKeys[slot.Purpose] {
			clear(wrapping)
			return d, errors.New("wrapping material changed during custody preparation")
		}
		if subtle.ConstantTimeCompare(wrapping, dek) == 1 {
			clear(wrapping)
			return d, errors.New("wrapping key must be independent of the DEK")
		}
		pending, err := b.Wrap(slot.Purpose, wrapping, dek)
		clear(wrapping)
		if err != nil {
			return d, err
		}
		next := masterkey.KeySlot{ID: pending.ID, Purpose: pending.Purpose, Provider: pending.Provider, KeyReference: pending.KeyReference, Algorithm: pending.Algorithm, WrappedKey: pending.WrappedKey, MasterKeyFingerprint: k.ActiveFingerprint, CreatedAt: now, UpdatedAt: now, VerifiedAt: &now, State: masterkey.KeySlotActive, Revision: slot.Revision + 1}
		unwrapped, err := (masterkey.LocalUnwrapper{Binding: b, Purpose: slot.Purpose, Path: path}).Unwrap(ctx, next)
		ok := err == nil && subtle.ConstantTimeCompare(unwrapped, dek) == 1
		clear(unwrapped)
		if !ok {
			return d, errors.New("candidate wrapping did not verify")
		}
		d.Slots[i] = next
	}
	return d, d.Validate()
}

func appendLocalAudit(ctx context.Context, cfg config.Config, s *boltstore.Store, key []byte, out *LocalOperationResult, previous uint64) (retErr error) {
	log, err := audit.Open(cfg.AuditPath(), key)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, log.Close()) }()
	event, err := id.New("aud")
	if err != nil {
		return err
	}
	_, err = log.Append(ctx, audit.Event{EventID: event, OccurredAt: time.Now().UTC(), ActorType: "local_cli", Action: "security.local_custody." + out.Operation, TargetType: "instance", TargetID: out.InstanceID, Outcome: "success", Metadata: map[string]any{"operation_id": out.OperationID, "previous_revision": strconv.FormatUint(previous, 10), "revision": strconv.FormatUint(out.Revision, 10)}})
	if err != nil {
		return err
	}
	return checkpointAudit(s, log.Summary())
}

func (j *localJob) verifyCandidate(ctx context.Context, cfg config.Config, intent *localIntent) (retErr error) {
	if err := checkLocalLayout(cfg); err != nil {
		return err
	}
	s, err := boltstore.OpenLocalCandidate(cfg.MetadataPath())
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, s.Close()) }()
	key, _, err := openLocalSlot(ctx, s, masterkey.KeySlotPrimary, cfg.Storage.MasterKey.Local.PrimaryFile)
	if err != nil {
		return err
	}
	defer clear(key)
	if j.recovery != "" {
		r, _, err := openLocalSlot(ctx, s, masterkey.KeySlotRecovery, j.recovery)
		defer clear(r)
		if err != nil || subtle.ConstantTimeCompare(key, r) != 1 {
			return errors.New("candidate Recovery verification failed")
		}
	}
	v, err := vault.New(key)
	if err != nil {
		return err
	}
	defer v.Close()
	if err := os.Remove(s.MetadataJournalPath()); err != nil {
		return err
	}
	if _, err := attachMetadataJournal(s, v, key, "local custody "+j.kind); err != nil {
		return err
	}
	if err := verifyCustodySnapshot(ctx, cfg, s, key); err != nil {
		return err
	}
	ledgerKey, err := loadLedgerHMACKey(s, v, key)
	if err != nil {
		return err
	}
	defer clear(ledgerKey)
	auth, err := vault.DeriveGovernanceHMACKey(ledgerKey)
	if err != nil {
		return err
	}
	defer clear(auth)
	log, err := governance.OpenWithOptions(cfg.GovernancePath(), auth, governance.Options{Replica: true, RequireExisting: true})
	if err == nil {
		if err := errors.Join(verifyGovernanceReplicaBackup(s, log, auth), log.Close()); err != nil {
			return fmt.Errorf("verify Governance anchor: %w", err)
		}
	} else {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("verify Governance: %w", err)
		}
		if _, err := s.GovernanceJournalAnchor(); !errors.Is(err, boltstore.ErrNotFound) {
			return errGovernanceAnchorMismatch
		}
	}
	if _, err := backupProviderObjectFiles(ctx, s, filepath.Join(cfg.Storage.DataDir, "provider-objects"), v); err != nil {
		return err
	}

	// Bind the verified bytes to this attempt and refuse to publish an
	// unlock file copied into the tree after the initial preflight.
	keys := [][]byte{key}
	for _, input := range []struct {
		purpose masterkey.KeySlotPurpose
		path    string
	}{{masterkey.KeySlotPrimary, cfg.Storage.MasterKey.Local.PrimaryFile}, {masterkey.KeySlotRecovery, j.recovery}} {
		if input.path == "" {
			continue
		}
		material, err := masterkey.LoadLocalKey(input.path)
		if err != nil {
			return err
		}
		defer clear(material)
		if sha256.Sum256(material) != j.wrappingKeys[input.purpose] {
			return errors.New("unlock material changed during verification")
		}
		keys = append(keys, material)
	}
	if j.archive != nil {
		keys = append(keys, j.archive.key)
	}
	intent.CandidateDigest, err = treeDigest(ctx, cfg.Storage.DataDir, keys...)
	return err
}
