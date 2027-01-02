package app

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"syscall"

	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/masterkey"
	"github.com/akz142857/Halro/internal/replication"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/vault"
)

type LocalMigrationPlan struct {
	DryRun         bool     `json:"dry_run"`
	SourceMode     string   `json:"source_mode"`
	TargetMode     string   `json:"target_mode"`
	InstanceID     string   `json:"instance_id,omitempty"`
	SeedInstanceID bool     `json:"would_seed_instance_id"`
	KeyVersion     uint64   `json:"key_version"`
	Generation     uint64   `json:"planned_wrapping_generation"`
	Primary        string   `json:"primary_check"`
	Recovery       string   `json:"recovery_check"`
	CandidateBytes uint64   `json:"candidate_bytes_lower_bound"`
	AvailableBytes uint64   `json:"available_bytes"`
	Changes        []string `json:"planned_changes"`
	Pending        []string `json:"not_verified"`
}

// PlanLocalMigration never opens a writable store, seeds an ID, creates a
// lock or writes a candidate. A later apply must repeat all checks under lock.
func PlanLocalMigration(ctx context.Context, sourcePath, targetPath, recovery string) (LocalMigrationPlan, error) {
	var empty LocalMigrationPlan
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	opts := config.LoadOptions{SkipListenerValidation: true}
	src, err := config.Load(sourcePath, opts)
	if err != nil {
		return empty, errors.New("invalid source configuration: run config check on the File configuration")
	}
	dst, err := config.Load(targetPath, opts)
	if err != nil {
		return empty, errors.New("invalid target configuration: check Local settings and key location with config check")
	}
	if src.Storage.MasterKey.Mode != config.MasterKeyModeFile || dst.Storage.MasterKey.Mode != config.MasterKeyModeLocal || src.Replication != nil || dst.Replication != nil {
		return empty, errors.New("migration requires a standalone File source and a standalone Local target")
	}
	primary := dst.Storage.MasterKey.Local.PrimaryFile
	dst.Storage.MasterKey = src.Storage.MasterKey
	if !reflect.DeepEqual(src, dst) {
		return empty, errors.New("only storage.master_key may change during migration")
	}
	data := src.Storage.DataDir
	if err := replication.GuardStandaloneAccess(data, false, "key migration"); err != nil {
		return empty, err
	}
	pub, err := lock.AcquireExistingPublication(data)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return empty, fmt.Errorf("cannot inspect during publication: %w", err)
	}
	defer pub.Close()
	guard, err := lock.AcquireExistingReadOnly(data)
	if err != nil {
		return empty, fmt.Errorf("stop the service and check the original data volume: %w", err)
	}
	defer guard.Close()
	if err := lock.RejectLocal(data); err != nil {
		return empty, err
	}
	if err := replication.GuardStandaloneAccess(data, false, "key migration"); err != nil {
		return empty, err
	}

	return inspectMigration(ctx, src, primary, recovery, sourcePath, targetPath)
}

func inspectMigration(ctx context.Context, src config.Config, primary, recovery, sourcePath, targetPath string) (LocalMigrationPlan, error) {
	var empty LocalMigrationPlan
	data := src.Storage.DataDir
	plan := LocalMigrationPlan{DryRun: true, SourceMode: "file", TargetMode: "local", Generation: 1, Primary: "material_checked", Recovery: "not_supplied",
		Changes: []string{"preserve_dek_and_gateway_keys", "wrap_primary_and_recovery", "require_local_reader", "switch_configuration_offline"},
		Pending: []string{"backup_restore_drill", "historical_file_key_isolation", "slot_unlock", "publication_and_restart"}}
	dek, err := checkMigrationKeys(ctx, &plan, src.Storage.MasterKey.File, primary, recovery, data, sourcePath, targetPath)
	if err != nil {
		return empty, err
	}
	defer clear(dek)
	if recovery != "" {
		plan.Recovery = "material_checked"
	} else {
		plan.Pending = append(plan.Pending, "recovery_material")
	}

	s, err := boltstore.OpenReadOnly(src.MetadataPath())
	if err != nil {
		return empty, errors.New("source must be an existing File instance at the current schema: complete the File upgrade first")
	}
	defer s.Close()
	if err := s.CheckCustodyProjection(); err != nil {
		return empty, err
	}
	k, err := s.VaultKeyring()
	// A completed File rotation keeps PreviousFingerprint. Only a live
	// bridge or unfinished operation blocks a new wrapping generation.
	if err != nil || k.ActiveFingerprint != keyFingerprint(dek) || len(k.RecoveryEnvelope) != 0 || k.RotationOperationID != "" {
		return empty, errors.New("check the File key and complete any interrupted rotation before migration")
	}
	if err := checkMigrationIntents(ctx, s); err != nil {
		return empty, err
	}
	if err := verifyCustodySnapshot(ctx, src, s, dek); err != nil {
		return empty, errors.New("source Vault, metadata journal, audit or ledger verification failed: run doctor and reconcile before migration")
	}
	plan.KeyVersion = k.ActiveKeyVersion
	instance, err := s.CustodyInstanceID()
	switch {
	case errors.Is(err, boltstore.ErrNotFound):
		plan.SeedInstanceID = true
	case err != nil || !instanceIDFormat.MatchString(instance):
		return empty, errors.New("invalid source instance identity")
	default:
		plan.InstanceID = instance
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	return plan, nil
}

// Only emit identities produced by id.New("ins"), never arbitrary metadata.
var instanceIDFormat = regexp.MustCompile(`^ins_[0-9abcdefghjkmnpqrstvwxyz]{26}$`)

func checkMigrationIntents(ctx context.Context, s *boltstore.Store) error {
	if _, err := s.KeySlotDescriptor(ctx); !errors.Is(err, boltstore.ErrNotFound) {
		return errors.New("source contains a slot descriptor or cannot be identified as File")
	}
	return checkCustodyIntents(ctx, s)
}
func checkCustodyIntents(ctx context.Context, s *boltstore.Store) error {
	pending := errors.New("finish pending operations and audit delivery on the original instance first")
	if _, err := s.KeySlotAuditIntent(); !errors.Is(err, boltstore.ErrNotFound) {
		return pending
	}
	if _, err := s.MasterKeyRotationAuditIntent(); !errors.Is(err, boltstore.ErrNotFound) {
		return pending
	}
	if n, err := s.PendingAdminAuditIntentCount(ctx); err != nil || n != 0 {
		return pending
	}
	if intents, err := s.ListPendingPricingAuditIntents(ctx); err != nil || len(intents) > 0 {
		return pending
	}
	if intents, err := s.ListPendingAdminMFAAudits(ctx); err != nil || len(intents) > 0 {
		return pending
	}
	return nil
}

func checkMigrationKeys(ctx context.Context, plan *LocalMigrationPlan, file, primary, recovery, data string, configs ...string) ([]byte, error) {
	roots := []string{".", data}
	for _, path := range configs {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, errors.New("cannot resolve configuration location")
		}
		roots = append(roots, filepath.Dir(path), filepath.Dir(real))
	}
	// Match the historical File warning before custody changes. Do not
	// traverse unrelated working or configuration trees or remove secrets.
	for _, root := range roots {
		if hasLegacyKey(root) {
			return nil, errors.New("possible historical master.key copy in instance tree: isolate it before migration")
		}
	}
	paths := []string{file, primary}
	if recovery != "" {
		paths = append(paths, recovery)
	}
	var material [][]byte
	defer func() {
		for _, key := range material {
			clear(key)
		}
	}()
	for i, path := range paths {
		role := []string{"File", "Primary", "Recovery"}[i]
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || keypath.Outside(path, roots...) != nil {
			return nil, fmt.Errorf("provide an absolute external %s key outside both configuration trees, working and data directories", role)
		}
		for j, other := range paths {
			if i != j && keypath.Outside(path, filepath.Dir(other)) != nil {
				return nil, errors.New("use separate private directories for all supplied keys")
			}
		}
		key, err := masterkey.LoadLocalKey(path)
		if err != nil {
			return nil, fmt.Errorf("%s material: %w", role, err)
		}
		for _, other := range material {
			if subtle.ConstantTimeCompare(key, other) == 1 {
				clear(key)
				return nil, errors.New("File, Primary and Recovery must be independent keys")
			}
		}
		material = append(material, key)
	}
	if plan != nil {
		var err error
		plan.CandidateBytes, plan.AvailableBytes, err = migrationSpace(ctx, data, material...)
		if err != nil {
			return nil, err
		}
	}
	dek := material[0]
	material = material[1:]
	return dek, nil
}

// A sibling copy is the minimum, not a reservation or a guarantee that
// journal growth, metadata, quotas and allocation overhead will fit.
func migrationSpace(ctx context.Context, data string, keys ...[]byte) (uint64, uint64, error) {
	var stats syscall.Statfs_t
	parent := filepath.Dir(data)
	if err := syscall.Statfs(parent, &stats); err != nil {
		return 0, 0, errors.New("cannot check candidate filesystem capacity")
	}
	root, err := os.Stat(parent)
	if err != nil {
		return 0, 0, err
	}
	device := root.Sys().(*syscall.Stat_t).Dev
	var size uint64
	err = filepath.WalkDir(data, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Dev != device {
			return errors.New("candidate and data must share one filesystem")
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() || st.Nlink != 1 || info.Size() < 0 || uint64(info.Size()) > math.MaxUint64-size {
			return errors.New("cannot safely stage this data tree: check links, special files and sizes")
		}
		if len(keys) != 0 && info.Size() == vault.MasterKeySize {
			if err := rejectKeyCopy(path, keys); err != nil {
				return err
			}
		}
		size += uint64(info.Size())
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	available := uint64(stats.Bavail) * uint64(stats.Bsize)
	if size > available {
		return 0, 0, errors.New("insufficient space for even one offline candidate")
	}
	return size, available, nil
}

// Only compare normal key-sized files in the tree already being copied.
// Do not retain their contents or report paths in diagnostics.
func rejectKeyCopy(path string, keys [][]byte) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.New("cannot inspect a key-sized data file")
	}
	var buf [vault.MasterKeySize]byte
	defer clear(buf[:])
	_, readErr := io.ReadFull(f, buf[:])
	if errors.Join(readErr, f.Close()) != nil {
		return errors.New("data file changed during custody inspection")
	}
	for _, k := range keys {
		if subtle.ConstantTimeCompare(buf[:], k) == 1 {
			return errors.New("data tree contains a copy of supplied key material: isolate it before publication")
		}
	}
	return nil
}
