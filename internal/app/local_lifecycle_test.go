package app

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/masterkey"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/vault"
)

func localCfg(t *testing.T, path string) config.Config {
	t.Helper()
	c, err := config.Load(path, config.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func changeOK(t *testing.T, kind, src, dst, rec, id string) LocalOperationResult {
	t.Helper()
	r, err := ChangeLocalCustody(t.Context(), kind, src, dst, rec, id)
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	return r
}
func restartLocal(t *testing.T, cfg config.Config) {
	t.Helper()
	runtime, err := Open(t.Context(), cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyAudit(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyLedger(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

func TestLocalBFileLifecycle(t *testing.T) {
	ctx := t.Context()
	file, src, dst, primary, recovery := migrationFixture(t)
	if err := BootstrapAdmin(ctx, file, "admin", []byte("correct horse battery staple")); err != nil {
		t.Fatal(err)
	}
	_, err := Bootstrap(ctx, file, BootstrapOptions{ProviderName: "Demo", ProviderType: domain.ProviderOpenAI, ProviderBaseURL: "https://p1.invalid/v1", ProviderModel: "demo", PublicModel: "smoke", ProjectName: "test", BillingMode: domain.BillingModeFree}, []byte("test-provider-secret"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := RotateMasterKey(ctx, file, localTestKey(t)); err != nil {
			t.Fatal(err)
		}
	}
	originalMFA := seedMigrationAuthenticator(t, file)
	before := custodySnapshot(t, file.Storage.DataDir)
	first := changeOK(t, localMigrate, src, dst, recovery, "m1")
	if first.KeyVersion != 3 || first.Generation != 1 || !first.SwitchConfig {
		t.Fatal(first)
	}
	for name, sum := range before {
		rel, _ := filepath.Rel(file.Storage.DataDir, name)
		if custodySnapshot(t, first.PreviousDataDir)[filepath.Join(first.PreviousDataDir, rel)] != sum {
			t.Fatal("previous tree changed", rel)
		}
	}
	if err := os.Remove(file.Storage.MasterKey.File); err != nil {
		t.Fatal(err)
	}
	if retry := changeOK(t, localMigrate, src, dst, recovery, "m1"); !reflect.DeepEqual(first, retry) {
		t.Fatal("retry changed result")
	}
	if _, err := ChangeLocalCustody(ctx, localMigrate, src, dst, localTestKey(t), "m1"); err == nil {
		t.Fatal("accepted conflicting retry")
	}
	cfg := localCfg(t, dst)
	if _, err := InitializeExplicitIfNeeded(file); err == nil {
		t.Fatal("stale File allowed")
	}
	restartLocal(t, cfg)
	verifyLocalAuthenticator(t, cfg, originalMFA, false)
	seedLocalAdminState(t, cfg)
	nextRecovery := localTestKey(t)
	rewrapped := changeOK(t, localRecovery, dst, "", nextRecovery, "rw")
	if rewrapped.KeyVersion != 3 || rewrapped.Revision != first.Revision+1 {
		t.Fatal(rewrapped)
	}
	if _, err := ChangeLocalCustody(ctx, localRotate, dst, "", recovery, "rotate"); err == nil {
		t.Fatal("accepted superseded Recovery")
	}
	checkLocalAdminState(t, cfg, true)
	rotated := changeOK(t, localRotate, dst, "", nextRecovery, "rotate")
	checkLocalAdminState(t, cfg, false)
	if rotated.KeyVersion != 4 || rotated.Generation != 2 {
		t.Fatal(rotated)
	}
	restartLocal(t, cfg)
	next := filepath.Join(filepath.Dir(dst), "planned.yaml")
	newKey := localTestKey(t)
	if err := os.WriteFile(next, []byte(strings.Replace(string(localBytes(t, dst)), primary, newKey, 1)), 0400); err != nil {
		t.Fatal(err)
	}
	seedLocalAdminState(t, cfg)
	changeOK(t, localPrimary, dst, next, nextRecovery, "planned")
	checkLocalAdminState(t, localCfg(t, next), true)
	if _, err := InspectInitialization(cfg); err == nil {
		t.Fatal("previous Primary admitted")
	}
	if err := os.Remove(newKey); err != nil {
		t.Fatal(err)
	}
	rescue := next + ".rescue"
	if err := os.WriteFile(rescue, []byte(strings.Replace(string(localBytes(t, next)), newKey, localTestKey(t), 1)), 0400); err != nil {
		t.Fatal(err)
	}
	out := changeOK(t, localRescue, next, rescue, nextRecovery, "rescue")
	if out.KeyVersion != 4 || out.InstanceID != first.InstanceID {
		t.Fatal(out)
	}
	checkLocalAdminState(t, localCfg(t, rescue), false)
	restartLocal(t, localCfg(t, rescue))
	verifyLocalAuthenticator(t, localCfg(t, rescue), originalMFA, true)
}

func TestLocalPublicationInterruptions(t *testing.T) {
	for _, point := range []string{"after_intent", "after_compaction", "before_exchange", "after_exchange", "after_parent_sync"} {
		t.Run(point, func(t *testing.T) {
			file, src, dst, _, recovery := migrationFixture(t)
			stop := errors.New("interrupted")
			job := localJob{kind: localMigrate, id: "retry", source: src, target: dst, recovery: recovery, hook: func(p string) error {
				if p == point {
					return stop
				}
				return nil
			}}
			if _, err := job.run(t.Context()); !errors.Is(err, stop) {
				t.Fatal(err)
			}
			// Preparation errors which returned normally can explicitly abandon an unpublished candidate.
			if point != "after_compaction" {
				if err := lock.CheckPublication(file.Storage.DataDir); err == nil {
					t.Fatal("missing durable intent")
				}
				if _, err := InitializeIfNeeded(file); err == nil {
					t.Fatal("initialized during interruption")
				}
				if _, err := ChangeLocalCustody(t.Context(), localMigrate, src, dst, localTestKey(t), "retry"); err == nil {
					t.Fatal("key substitution allowed")
				}
			}
			result := changeOK(t, localMigrate, src, dst, recovery, "retry")
			if result.KeyVersion != 1 {
				t.Fatal(result)
			}
			cfg := localCfg(t, dst)
			before := custodySnapshot(t, file.Storage.DataDir)
			changeOK(t, localMigrate, src, dst, recovery, "retry")
			if !reflect.DeepEqual(before, custodySnapshot(t, file.Storage.DataDir)) {
				t.Fatal("duplicate write on retry")
			}
			restartLocal(t, cfg)
		})
	}
}

func TestLocalBArchiveRecovery(t *testing.T) {
	ctx := t.Context()
	_, src, dst, primary, recovery := migrationFixture(t)
	result := changeOK(t, localMigrate, src, dst, recovery, "migration")
	cfg := localCfg(t, dst)
	restartLocal(t, cfg)
	if err := BootstrapAdmin(ctx, cfg, "admin", []byte("correct horse battery staple")); err != nil {
		t.Fatal(err)
	}
	seedLocalAdminState(t, cfg)
	archive := filepath.Join(t.TempDir(), "local.hmbk")
	key := localBytes(t, localTestKey(t))
	if _, err := CreateBackup(ctx, cfg, dst, archive, localBytes(t, primary)); err == nil {
		t.Fatal("reused Primary")
	}
	if _, err := CreateBackup(ctx, cfg, dst, archive, localBytes(t, recovery)); err == nil {
		t.Fatal("reused Recovery")
	}
	manifest, err := CreateBackup(ctx, cfg, dst, archive, key)
	if err != nil {
		t.Fatal(err)
	}
	m, err := VerifyBackup(archive, key)
	if err != nil || m.FormatVersion != 5 || m.Local.InstanceID != result.InstanceID || m.RestoreDrillVerified {
		t.Fatalf("invalid manifest %v %v", m.Local, err)
	}
	target := cfg
	target.Storage.DataDir = filepath.Join(t.TempDir(), "normal")
	if _, err := RestoreBackup(ctx, target, archive, key, "wrong-id"); err == nil {
		t.Fatal("accepted wrong confirmation")
	}
	if _, err := os.Stat(target.Storage.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created target on wrong confirmation")
	}
	damaged := localBytes(t, archive)
	damaged[len(damaged)/2] ^= 1
	corrupt := archive + ".corrupt"
	if err := os.WriteFile(corrupt, damaged, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreBackup(ctx, target, corrupt, key, m.BackupID); err == nil {
		t.Fatal("restored damaged archive")
	}
	if _, err := os.Stat(target.Storage.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created target on corrupted archive")
	}
	normal, err := RestoreBackup(ctx, target, archive, key, manifest.BackupID)
	if err != nil {
		t.Fatal(err)
	}
	if normal.UnlockPath != "primary" || !normal.VaultVerified {
		t.Fatal(normal)
	}
	store, err := boltstore.OpenLocal(target.MetadataPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	head, err := store.MetadataJournalState()
	if e := store.Close(); e != nil {
		t.Fatal(e)
	}
	if err != nil || head.Epoch != manifest.Metadata.MetadataJournalEpoch+1 {
		t.Fatalf("journal epoch %d -> %d: %v", manifest.Metadata.MetadataJournalEpoch, head.Epoch, err)
	}
	checkLocalAdminState(t, target, false)
	restartLocal(t, target)
	// Restore over the same instance, then lose the acknowledgement.
	// The retry must not perform a second exchange or clear the wrong intent.
	stop := errors.New("lost acknowledgement")
	job := localJob{kind: localRestore, id: "replace", dst: target, archive: &localArchive{manifest: m, key: key, path: archive}, hook: func(step string) error {
		if step == "after_exchange" {
			return stop
		}
		return nil
	}}
	if _, err := job.run(ctx); !errors.Is(err, stop) {
		t.Fatal("did not interrupt restore", err)
	}
	if _, err := InspectInitialization(target); err == nil {
		t.Fatal("accepted pending restore")
	}
	replaced, err := RestoreBackupWithOptions(ctx, target, archive, key, m.BackupID, RestoreOptions{OperationID: "replace"})
	if err != nil || replaced.PreviousDataDir == "" {
		t.Fatal("failed to resume restore", err)
	}
	if _, err := os.Stat(filepath.Join(replaced.PreviousDataDir, target.Storage.MetadataFile)); err != nil {
		t.Fatal(err)
	}
	restartLocal(t, target)
	otherFile, otherSrc, otherDst, _, otherRec := migrationFixture(t)
	changeOK(t, localMigrate, otherSrc, otherDst, otherRec, "other")
	otherBefore := custodySnapshot(t, otherFile.Storage.DataDir)
	if _, err := RestoreBackup(ctx, localCfg(t, otherDst), archive, key, m.BackupID); err == nil || !reflect.DeepEqual(otherBefore, custodySnapshot(t, otherFile.Storage.DataDir)) {
		t.Fatal("restore over unrelated instance")
	}
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	target.Storage.DataDir = filepath.Join(t.TempDir(), "rescue")
	target.Storage.MasterKey.Local = &config.LocalMasterKey{PrimaryFile: localTestKey(t)}
	if _, err := RestoreBackup(ctx, target, archive, key, m.BackupID); err == nil {
		t.Fatal("outer key alone allowed")
	}
	opts := RestoreOptions{RecoveryKeyFile: localTestKey(t), OperationID: "rescue"}
	if _, err := RestoreBackupWithOptions(ctx, target, archive, key, m.BackupID, opts); err == nil {
		t.Fatal("wrong recovery")
	}
	opts.RecoveryKeyFile = recovery
	rescued, err := RestoreBackupWithOptions(ctx, target, archive, key, m.BackupID, opts)
	if err != nil || !rescued.RecoveryAudited {
		t.Fatal(rescued, err)
	}
	retry, err := RestoreBackupWithOptions(ctx, target, archive, key, m.BackupID, opts)
	if err != nil || !reflect.DeepEqual(rescued, retry) {
		t.Fatal(retry, err)
	}
	checkLocalAdminState(t, target, false)
	restartLocal(t, target)
}

func seedLocalAdminState(t *testing.T, cfg config.Config) {
	t.Helper()
	ctx := t.Context()
	s, err := openOfflineMetadata(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := attachMetadataJournalForCLI(ctx, cfg, s, "synthetic admin state"); err != nil {
		t.Fatal(err)
	}
	u, err := s.GetAdminUser(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for i := byte(1); i <= 8; i++ {
		hash := [32]byte{i}
		if err := s.PutAdminSession(ctx, domain.AdminSession{IDHash: hash, Username: "admin", Generation: u.SessionGeneration, CreatedAt: now, LastSeenAt: now, AbsoluteExpiresAt: now.Add(time.Hour), IdleExpiresAt: now.Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutAdminMFAChallenge(ctx, domain.AdminMFAChallenge{IDHash: hash, Username: "admin" + strconv.Itoa(int(i)), Purpose: domain.AdminMFAChallengeLogin, CreatedAt: now, ExpiresAt: now.Add(time.Minute), AttemptsRemaining: 5, SessionGeneration: u.SessionGeneration}); err != nil {
			t.Fatal(err)
		}
	}
}

func checkLocalAdminState(t *testing.T, cfg config.Config, active bool) {
	t.Helper()
	s, err := boltstore.OpenLocal(cfg.MetadataPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := byte(1); i <= 8; i++ {
		_, session := s.GetAdminSession(t.Context(), [32]byte{i})
		_, challenge := s.GetAdminMFAChallenge(t.Context(), [32]byte{i})
		for _, e := range []error{session, challenge} {
			if active && e != nil || !active && !errors.Is(e, boltstore.ErrNotFound) {
				t.Fatalf("admin transient state #%d expected active=%v; session=%v challenge=%v", i, active, session, challenge)
			}
		}
	}
}

func TestLocalPublicationProcessDeath(t *testing.T) {
	if point := os.Getenv("HALRO_TEST_LOCAL_EXIT"); point != "" {
		job := localJob{source: os.Getenv("HALRO_TEST_SOURCE"), target: os.Getenv("HALRO_TEST_TARGET"), recovery: os.Getenv("HALRO_TEST_RECOVERY"), kind: localMigrate, id: "power", hook: func(step string) error {
			if step == point {
				os.Exit(77)
			}
			return nil
		}}
		_, err := job.run(t.Context())
		t.Fatal("did not interrupt", err)
	}
	for _, point := range []string{"after_intent", "after_compaction", "before_exchange", "after_exchange", "after_parent_sync"} {
		t.Run(point, func(t *testing.T) {
			file, src, dst, _, rec := migrationFixture(t)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLocalPublicationProcessDeath$")
			cmd.Env = append(os.Environ(), "HALRO_TEST_LOCAL_EXIT="+point, "HALRO_TEST_SOURCE="+src, "HALRO_TEST_TARGET="+dst, "HALRO_TEST_RECOVERY="+rec)
			raw, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 77 {
				t.Fatalf("unexpected exit: %v %s", err, raw)
			}
			if _, err := InitializeIfNeeded(file); err == nil {
				t.Fatal("undetected interruption")
			}
			result := changeOK(t, localMigrate, src, dst, rec, "power")
			if result != changeOK(t, localMigrate, src, dst, rec, "power") {
				t.Fatal("second commit")
			}
			summary, err := VerifyAudit(t.Context(), localCfg(t, dst))
			if err != nil || summary.Records != 1 {
				t.Fatalf("expected exactly one completion audit: %+v %v", summary, err)
			}
		})
	}
}

func TestLocalPublicationContentionAndFullDisk(t *testing.T) {
	file, src, dst, _, rec := migrationFixture(t)
	before := custodySnapshot(t, file.Storage.DataDir)
	job := localJob{kind: localMigrate, id: "full", source: src, target: dst, recovery: rec, hook: func(step string) error {
		if step == "after_compaction" {
			if _, err := ChangeLocalCustody(t.Context(), localMigrate, src, dst, rec, "racing"); !errors.Is(err, lock.ErrAlreadyLocked) {
				t.Fatal("second writer allowed", err)
			}
			if r, err := Open(t.Context(), file, slog.Default()); err == nil {
				r.Close()
				t.Fatal("concurrent startup")
			}
			return syscall.ENOSPC
		}
		return nil
	}}
	if _, err := job.run(t.Context()); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, custodySnapshot(t, file.Storage.DataDir)) {
		t.Fatal("changed File on ENOSPC")
	}
	changeOK(t, localMigrate, src, dst, rec, "full")
}

const migrationTOTP = "12345678901234567890"

func seedMigrationAuthenticator(t *testing.T, cfg config.Config) []byte {
	t.Helper()
	s, err := openMetadataForTest(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key, err := vault.LoadMasterKey(cfg.Storage.MasterKey.File)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	v, err := vault.New(key)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	ciphertext, err := v.EncryptAdminMFA("mfa_local", "admin", []byte(migrationTOTP))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := s.PutAdminMFAAuthenticator(t.Context(), domain.AdminMFAAuthenticator{ID: "mfa_local", Username: "admin", Name: "phone", Type: domain.AdminMFATypeTOTP, SecretCiphertext: ciphertext, Status: domain.AdminMFAStatusActive, CreatedAt: now, ConfirmedAt: &now}, 0); err != nil {
		t.Fatal(err)
	}
	return ciphertext
}

func verifyLocalAuthenticator(t *testing.T, cfg config.Config, original []byte, rotated bool) {
	t.Helper()
	s, err := boltstore.OpenLocal(cfg.MetadataPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key, _, err := openLocalSlot(t.Context(), s, masterkey.KeySlotPrimary, cfg.Storage.MasterKey.Local.PrimaryFile)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	v, err := vault.New(key)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	a, err := s.GetAdminMFAAuthenticator(t.Context(), "admin", "mfa_local")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := v.DecryptAdminMFA(a.ID, a.Username, a.SecretCiphertext)
	defer clear(plain)
	if err != nil || string(plain) != migrationTOTP || bytes.Equal(a.SecretCiphertext, original) == rotated {
		t.Fatal("incorrect MFA rewrite", err)
	}
}

func TestLocalBRetainedCiphertext(t *testing.T) {
	cfg, src, dst, _, recovery := migrationFixture(t)
	dir := filepath.Join(cfg.Storage.DataDir, "failures")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "capture.bin")
	if err := os.WriteFile(path, []byte("retained"), 0600); err != nil {
		t.Fatal(err)
	}
	changeOK(t, localMigrate, src, dst, recovery, "migration")
	if string(localBytes(t, path)) != "retained" {
		t.Fatal("lost retained data")
	}
	before := custodySnapshot(t, cfg.Storage.DataDir)
	if _, err := ChangeLocalCustody(t.Context(), localRotate, dst, "", recovery, "blocked"); !errors.Is(err, errRetainedVaultCiphertext) {
		t.Fatal("missing rotation guard", err)
	}
	if !reflect.DeepEqual(before, custodySnapshot(t, cfg.Storage.DataDir)) {
		t.Fatal("changed source on refusal")
	}
}
