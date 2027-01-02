package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/masterkey"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"go.etcd.io/bbolt"
)

func localTestKey(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.key")
	if err := os.Chmod(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, key, 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func localFixture(t *testing.T) (config.Config, string, string) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Storage.MasterKey = config.MasterKey{Mode: config.MasterKeyModeLocal, Local: &config.LocalMasterKey{PrimaryFile: localTestKey(t)}}
	return cfg, filepath.Join(filepath.Dir(cfg.Storage.DataDir), "config.yaml"), localTestKey(t)
}

func localBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLocalCustodyInitializeAndRestart(t *testing.T) {
	ctx := t.Context()
	cfg, path, recovery := localFixture(t)
	if _, err := InitializeLocal(ctx, cfg, path, recovery, true); err == nil {
		t.Fatal("if-needed created local storage")
	}
	if _, err := InitializeIfNeeded(cfg); err == nil {
		t.Fatal("start created local storage")
	}
	if err := os.Mkdir(cfg.Storage.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	result, err := InitializeLocal(ctx, cfg, path, recovery, false)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Initialized || !result.PrimaryVerified || !result.RecoveryVerified || result.KeyVersion != 1 || result.Generation != 1 || result.InstanceID == "" {
		t.Fatalf("result %+v", result)
	}
	primary := cfg.Storage.MasterKey.Local.PrimaryFile
	s, err := boltstore.OpenLocal(cfg.MetadataPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	dek, _, err := openLocalSlot(ctx, s, masterkey.KeySlotRecovery, recovery)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(dek)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, secret := range [][]byte{dek, localBytes(t, primary), localBytes(t, recovery), []byte(primary), []byte(recovery)} {
		if err := filepath.WalkDir(cfg.Storage.DataDir, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !e.IsDir() && bytes.Contains(localBytes(t, p), secret) {
				t.Fatal("plaintext custody material persisted")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(recovery); err != nil {
		t.Fatal(err)
	}
	check, err := InitializeLocal(ctx, cfg, path, "", true)
	if err != nil || check.Initialized || check.RecoveryVerified || !check.PrimaryVerified || check.InstanceID != result.InstanceID {
		t.Fatalf("idempotence %+v %v", check, err)
	}
	summary, err := VerifyAudit(ctx, cfg)
	if err != nil || summary.Records != 4 {
		t.Fatalf("expected two independent add and verify pairs: %d %v", summary.Records, err)
	}
	for range 2 {
		r, err := Open(ctx, cfg, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := acquireConfiguredLock(cfg); !errors.Is(err, lock.ErrAlreadyLocked) {
			t.Fatalf("concurrent local lock: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := VerifyLedger(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyAudit(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := InitializeLocal(ctx, cfg, path, "", false); err == nil {
		t.Fatal("reinitialized live state")
	}
}

func TestLocalCustodyInvalidMaterialNeverPublishes(t *testing.T) {
	for _, tc := range []string{"zero", "equal", "missing", "link", "hardlink", "perms", "executable", "parent", "short", "config", "data", "relative", "same-directory", "cancelled"} {
		t.Run(tc, func(t *testing.T) {
			cfg, path, recovery := localFixture(t)
			primary := cfg.Storage.MasterKey.Local.PrimaryFile
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var err error
			switch tc {
			case "zero":
				err = os.WriteFile(primary, make([]byte, 32), 0600)
			case "equal":
				err = os.WriteFile(recovery, localBytes(t, primary), 0600)
			case "missing":
				err = os.Remove(recovery)
			case "link":
				err = os.Symlink(recovery, recovery+".link")
				recovery += ".link"
			case "hardlink":
				err = os.Link(primary, primary+".other")
			case "executable":
				err = os.Chmod(recovery, 0700)
			case "perms":
				err = os.Chmod(primary, 0644)
			case "parent":
				err = os.Chmod(filepath.Dir(recovery), 0755)
			case "short":
				err = os.Truncate(primary, 31)
			case "config":
				path = filepath.Join(filepath.Dir(primary), "config.yaml")
			case "data":
				cfg.Storage.MasterKey.Local.PrimaryFile = filepath.Join(cfg.Storage.DataDir, "key")
			case "relative":
				recovery = "recovery.key"
			case "same-directory":
				other := filepath.Join(filepath.Dir(primary), "recovery")
				err = os.WriteFile(other, localBytes(t, recovery), 0600)
				recovery = other
			case "cancelled":
				cancel()
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := InitializeLocal(ctx, cfg, path, recovery, false); err == nil {
				t.Fatal("unsafe initialization")
			}
			if _, err := os.Stat(cfg.Storage.DataDir); !os.IsNotExist(err) {
				t.Fatal("partial publication")
			}
			if matches, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".halro-local-*")); len(matches) > 0 {
				t.Fatal("candidate leaked")
			}
		})
	}
}

func TestLocalCustodyRefusesDowngradeAndWrongPrimary(t *testing.T) {
	ctx := t.Context()
	cfg, path, recovery := localFixture(t)
	if _, err := InitializeLocal(ctx, cfg, path, recovery, false); err != nil {
		t.Fatal(err)
	}
	before := sha256.Sum256(localBytes(t, cfg.MetadataPath()))
	writer, err := boltstore.OpenLocal(cfg.MetadataPath(), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.ClearVaultRotationBridge(); err == nil {
		t.Fatal("legacy rotation changed Local state")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err := openLocalWriter(ctx, cfg, make([]byte, 32)); err == nil {
		s.Close()
		t.Fatal("write handle changed after preflight")
	}
	if l, err := lock.Acquire(cfg.Storage.DataDir); err == nil {
		l.Close()
		t.Fatal("legacy writer acquired lock")
	}
	if s, err := boltstore.Open(cfg.MetadataPath()); err == nil {
		s.Close()
		t.Fatal("legacy schema writable")
	}
	for _, key := range []string{recovery, localTestKey(t), cfg.Storage.MasterKey.Local.PrimaryFile + ".missing"} {
		bad := cfg
		bad.Storage.MasterKey.Local = &config.LocalMasterKey{PrimaryFile: key}
		if r, err := Open(ctx, bad, slog.Default()); err == nil {
			r.Close()
			t.Fatal("wrong or missing key admitted")
		}
		if _, err := InitializeLocal(ctx, bad, path, "", true); err == nil {
			t.Fatal("incorrect idempotence")
		}
		if _, err := ClockPricingOffline(ctx, bad, "absent", nil); err == nil || errors.Is(err, boltstore.ErrNotFound) {
			t.Fatal("pricing lookup ran without Primary")
		}
		if _, err := ListStoredRouteSuspensions(ctx, bad); err == nil {
			t.Fatal("unauthenticated offline access")
		}
	}
	file := cfg
	file.Storage.MasterKey = config.MasterKey{Mode: "file", File: localTestKey(t)}
	if r, err := Open(ctx, file, slog.Default()); err == nil {
		r.Close()
		t.Fatal("file downgrade accepted")
	}
	if _, err := InitializeExplicitIfNeeded(file); err == nil {
		t.Fatal("file config accepted")
	}
	if _, err := CreateBackupWithOptions(ctx, cfg, path, path+".bak", nil, CreateBackupOptions{}); err == nil {
		t.Fatal("accepted backup without a backup key")
	}
	if after := sha256.Sum256(localBytes(t, cfg.MetadataPath())); before != after {
		t.Fatal("failed operations wrote metadata")
	}
}

func TestLocalCustodyAuthenticatesOfflineSlotAndIdentity(t *testing.T) {
	for _, tc := range []string{"instance_id", "key_slot_descriptor", "vault_keyring", "vault_key_check", "audit_hmac_envelope", "ledger_hmac_envelope", "metadata_hmac_envelope", "local_custody", "schema_version"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			cfg, path, recovery := localFixture(t)
			if _, err := InitializeLocal(ctx, cfg, path, recovery, false); err != nil {
				t.Fatal(err)
			}
			db, err := bbolt.Open(cfg.MetadataPath(), 0600, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = db.Update(func(tx *bbolt.Tx) error {
				m := tx.Bucket([]byte("meta"))
				key := []byte(tc)
				raw := bytes.Clone(m.Get(key))
				if len(raw) == 0 {
					t.Fatal("missing stored field")
				}
				switch tc {
				case "key_slot_descriptor":
					var d masterkey.KeySlotDescriptor
					if err := json.Unmarshal(raw, &d); err != nil {
						return err
					}
					d.Slots[1].WrappedKey[2] ^= 1
					raw, err = json.Marshal(d)
					if err != nil {
						return err
					}
				case "vault_keyring":
					var k boltstore.VaultKeyring
					if err := json.Unmarshal(raw, &k); err != nil {
						return err
					}
					k.ActiveKeyVersion++
					raw, err = json.Marshal(k)
					if err != nil {
						return err
					}
				case "schema_version":
					clear(raw[:4])
				default:
					raw[len(raw)-1] ^= 1
				}
				return m.Put(key, raw)
			})
			if err := errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
			before := sha256.Sum256(localBytes(t, cfg.MetadataPath()))
			if r, err := Open(ctx, cfg, slog.Default()); err == nil {
				r.Close()
				t.Fatal("tampered state accepted")
			}
			if before != sha256.Sum256(localBytes(t, cfg.MetadataPath())) {
				t.Fatal("tampered state changed")
			}
		})
	}
}

func TestLocalCustodyModeIsolation(t *testing.T) {
	cfg, path, recovery := localFixture(t)
	for _, mutate := range []func(*config.Config){
		func(c *config.Config) { c.Replication = &config.Replication{} },
		func(c *config.Config) { c.Storage.MasterKey.Local = nil },
		func(c *config.Config) {
			c.Storage.MasterKey.Local = &config.LocalMasterKey{PrimaryFile: "relative.key"}
		},
		func(c *config.Config) { c.Storage.MasterKey.PrimarySlot = "kms" },
		func(c *config.Config) { c.Storage.MasterKey.File = localTestKey(t) },
		func(c *config.Config) { c.Storage.MasterKey.Mode = "file"; c.Storage.MasterKey.File = localTestKey(t) },
	} {
		invalid := cfg
		mutate(&invalid)
		if err := invalid.Validate(config.LoadOptions{}); err == nil {
			t.Fatal("accepted incompatible custody configuration")
		}
	}
	file := cfg
	file.Storage.MasterKey = config.MasterKey{Mode: config.MasterKeyModeFile, File: filepath.Join(filepath.Dir(path), "legacy.key")}
	if err := Initialize(file); err != nil {
		t.Fatal(err)
	}
	before, key := localBytes(t, file.MetadataPath()), localBytes(t, file.Storage.MasterKey.File)
	if _, err := InitializeLocal(t.Context(), cfg, path, recovery, false); err == nil {
		t.Fatal("implicitly converted File")
	}
	if _, err := InitializeLocal(t.Context(), cfg, path, recovery, true); err == nil {
		t.Fatal("misidentified File as Local")
	}
	if r, err := Open(t.Context(), cfg, slog.Default()); err == nil {
		r.Close()
		t.Fatal("opened File in Local mode")
	}
	if !bytes.Equal(before, localBytes(t, file.MetadataPath())) || !bytes.Equal(key, localBytes(t, file.Storage.MasterKey.File)) {
		t.Fatal("failed conversion changed File state")
	}
	if err := verifyFileBinding(t.Context(), file); err != nil {
		t.Fatal(err)
	}
}

func TestLocalCustodyConcurrentInit(t *testing.T) {
	cfg, path, recovery := localFixture(t)
	results := make(chan error, 2)
	ctx := t.Context()
	for range 2 {
		go func() { _, err := InitializeLocal(ctx, cfg, path, recovery, false); results <- err }()
	}
	one, two := <-results, <-results
	if (one == nil) == (two == nil) {
		t.Fatalf("expected exactly one publication, got %v and %v", one, two)
	}
	status, err := InspectLocalKeySlots(ctx, cfg)
	if err != nil || len(status.Slots) != 2 || !status.DescriptorReady {
		t.Fatal("invalid local slot status", err)
	}
	data, err := json.Marshal(status)
	if err != nil || bytes.Contains(data, []byte("key_reference")) || bytes.Contains(data, []byte("wrapped_key")) || bytes.Contains(data, []byte("fingerprint")) || bytes.Contains(data, []byte(recovery)) {
		t.Fatal("slot status leaked key material")
	}
}

func TestLocalCustodyIfNeededRequiresCompleteSnapshot(t *testing.T) {
	for _, tc := range []string{"audit", "ledger", "journal", "conflicting-flags", "linked-ledger", "missing-bucket", "pending-epoch"} {
		t.Run(tc, func(t *testing.T) {
			cfg, path, recovery := localFixture(t)
			if _, err := InitializeLocal(t.Context(), cfg, path, recovery, false); err != nil {
				t.Fatal(err)
			}
			var err error
			arg := ""
			switch tc {
			case "audit":
				err = os.Truncate(cfg.AuditPath(), 0)
			case "ledger":
				err = os.WriteFile(cfg.LedgerPath(), []byte{1}, 0600)
			case "journal":
				err = os.Truncate(filepath.Join(cfg.Storage.DataDir, boltstore.MetadataJournalFileName), 0)
			case "conflicting-flags":
				arg = recovery
			case "missing-bucket", "pending-epoch":
				err = damageCustodyProjection(cfg, tc)
			case "linked-ledger":
				err = os.Link(cfg.LedgerPath(), filepath.Join(t.TempDir(), "alias"))
			}
			if err != nil {
				t.Fatal(err)
			}
			before := custodySnapshot(t, cfg.Storage.DataDir)
			if _, err := InitializeLocal(t.Context(), cfg, path, arg, true); err == nil {
				t.Error("certified incomplete instance or ignored conflicting flags")
			}
			if !reflect.DeepEqual(before, custodySnapshot(t, cfg.Storage.DataDir)) {
				t.Fatal("inspection changed data")
			}
		})
	}
}

func damageCustodyProjection(cfg config.Config, which string) error {
	db, err := bbolt.Open(cfg.MetadataPath(), 0600, nil)
	if err != nil {
		return err
	}
	return errors.Join(db.Update(func(tx *bbolt.Tx) error {
		if which == "missing-bucket" {
			return tx.DeleteBucket([]byte("credentials"))
		}
		return tx.Bucket([]byte("meta")).Put([]byte("metadata_journal_schema_epoch_pending"), []byte("unfinished"))
	}), db.Close())
}

func custodySnapshot(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	files := make(map[string][32]byte)
	if err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			files[p] = [32]byte{}
		} else {
			files[p] = sha256.Sum256(localBytes(t, p))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

func TestLocalCustodyEarlierPreviewIsNotReinitialized(t *testing.T) {
	cfg, path, recovery := localFixture(t)
	initial, err := InitializeLocal(t.Context(), cfg, path, recovery, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(cfg.Storage.DataDir, lock.LocalMarker)); err != nil {
		t.Fatal(err)
	}
	before := custodySnapshot(t, cfg.Storage.DataDir)
	existing, err := InitializeLocal(t.Context(), cfg, path, "", true)
	if err != nil || existing.InstanceID != initial.InstanceID || existing.Initialized || !reflect.DeepEqual(before, custodySnapshot(t, cfg.Storage.DataDir)) {
		t.Fatalf("preview changed: %+v %v", existing, err)
	}
}

func TestLocalCustodyFileRestoreWithoutHiddenLock(t *testing.T) {
	file := testConfig(t)
	if err := Initialize(file); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "file.yaml")
	if err := os.WriteFile(configPath, []byte("version: 2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "file.hmbk")
	key := localBytes(t, localTestKey(t))
	manifest, err := CreateBackup(t.Context(), file, configPath, archive, key)
	if err != nil {
		t.Fatal(err)
	}
	cfg, path, recovery := localFixture(t)
	if _, err := InitializeLocal(t.Context(), cfg, path, recovery, false); err != nil {
		t.Fatal(err)
	}
	file.Storage.DataDir = cfg.Storage.DataDir
	if err := os.Rename(filepath.Join(cfg.Storage.DataDir, ".halro.lock"), filepath.Join(t.TempDir(), "omitted")); err != nil {
		t.Fatal(err)
	}
	for _, marker := range []bool{true, false} {
		if !marker {
			if err := os.Rename(filepath.Join(cfg.Storage.DataDir, lock.LocalMarker), filepath.Join(t.TempDir(), "omitted")); err != nil {
				t.Fatal(err)
			}
		}
		before := custodySnapshot(t, cfg.Storage.DataDir)
		if _, err := RestoreBackup(t.Context(), file, archive, key, manifest.BackupID); err == nil {
			t.Error("replaced Local with File backup")
		}
		if !reflect.DeepEqual(before, custodySnapshot(t, cfg.Storage.DataDir)) {
			t.Fatal("changed Local while refusing restore")
		}
	}
}
