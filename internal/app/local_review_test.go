package app

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/backup"
	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/masterkey"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/vault"
	"go.etcd.io/bbolt"
)

func TestLocalReviewFileResidue(t *testing.T) {
	for _, name := range []string{"default", "custom", "primary", "recovery"} {
		t.Run(name, func(t *testing.T) {
			cfg, src, dst, primary, recovery := migrationFixture(t)
			data := cfg.Storage.DataDir
			path, key := filepath.Join(data, "nested", "leftover.bin"), cfg.Storage.MasterKey.File
			switch name {
			case "default":
				path = filepath.Join(filepath.Dir(src), "master.key.old")
			case "primary":
				key = primary
			case "recovery":
				key = recovery
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, localBytes(t, key), 0600); err != nil {
				t.Fatal(err)
			}
			before := custodySnapshot(t, data)
			if _, err := PlanLocalMigration(t.Context(), src, dst, recovery); err == nil {
				t.Error("preflight missed local key copy")
			}
			if _, err := ChangeLocalCustody(t.Context(), localMigrate, src, dst, recovery, "residue"); err == nil {
				t.Error("published with local key copy")
			}
			if !reflect.DeepEqual(before, custodySnapshot(t, data)) {
				t.Fatal("changed original")
			}
		})
	}
}

func TestLocalReviewPublicationDrift(t *testing.T) {
	for _, name := range []string{"config", "candidate", "published", "primary-remount", "recovery-remount"} {
		t.Run(name, func(t *testing.T) {
			cfg, src, dst, primary, recovery := migrationFixture(t)
			data := cfg.Storage.DataDir
			before := custodySnapshot(t, data)
			stopped := errors.New("lost acknowledgement")
			job := localJob{kind: localMigrate, id: "drift", source: src, target: dst, recovery: recovery}
			mount := primary
			if name == "recovery-remount" {
				mount = recovery
			}
			old := localBytes(t, mount)
			job.hook = func(step string) error {
				if strings.HasSuffix(name, "-remount") {
					if step == "after_intent" {
						if err := os.WriteFile(mount, localBytes(t, localTestKey(t)), 0600); err != nil {
							t.Fatal(err)
						}
						return nil
					}
					if step == "before_exchange" {
						return os.WriteFile(mount, old, 0600)
					}
				}
				if name == "published" && step == "after_exchange" {
					return stopped
				}
				if step != "before_exchange" {
					return nil
				}
				switch name {
				case "config":
					if err := os.Chmod(dst, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(dst, []byte(strings.Replace(string(localBytes(t, dst)), primary, localTestKey(t), 1)), 0600); err != nil {
						t.Fatal(err)
					}
				case "candidate":
					in, err := readIntent(lock.CustodyIntentPath(data))
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(filepath.Join(filepath.Dir(data), in.Candidate, "ledger", "ledger.wal")); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			_, err := job.run(t.Context())
			if name == "published" {
				if !errors.Is(err, stopped) {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(data, "unexpected"), []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := job.run(t.Context()); err == nil || lock.CheckPublication(data) == nil {
					t.Fatal("accepted changed generation after exchange")
				}
				return
			}
			if err == nil || !reflect.DeepEqual(before, custodySnapshot(t, data)) {
				t.Fatal("published after drift")
			}
		})
	}
}

func TestLocalReviewRestoreTargetAndSnapshot(t *testing.T) {
	ctx := t.Context()
	_, src, dst, primary, rec := migrationFixture(t)
	changeOK(t, localMigrate, src, dst, rec, "first")
	cfg := localCfg(t, dst)
	archive := filepath.Join(t.TempDir(), "b.hmbk")
	key := localBytes(t, localTestKey(t))
	t.Run("different config bytes", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "different.hmbk")
		if _, err := CreateBackup(ctx, cfg, primary, other, key); err == nil {
			t.Fatal("accepted unlock file as config snapshot")
		}
		if _, err := os.Lstat(other); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("published an invalid backup")
		}
	})
	m, err := CreateBackup(ctx, cfg, dst, archive, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("input inside destination", func(t *testing.T) {
		mounted := filepath.Join(cfg.Storage.DataDir, "local.hmbk")
		if err := copyFileForBackup(archive, mounted); err != nil {
			t.Fatal(err)
		}
		if _, err := RestoreBackup(ctx, cfg, mounted, key, m.BackupID); err == nil {
			t.Fatal("restore moved its own retry input")
		}
	})
	t.Run("projection", func(t *testing.T) {
		changed := m
		changed.Metadata.TxID++
		job := localJob{kind: localRestore, dst: cfg, archive: &localArchive{manifest: m, key: key, path: archive}}
		stage := cfg
		stage.Storage.DataDir = t.TempDir()
		// Use the unmodified extraction, then check the snapshot against a mismatched position.
		if _, err := backup.Extract(archive, key, stage.Storage.DataDir); err != nil {
			t.Fatal(err)
		}
		stage.Storage.DataDir = filepath.Join(stage.Storage.DataDir, "data")
		stage.Storage.MetadataFile = "metadata.db"
		if err := job.checkArchiveSource(ctx, stage); err != nil {
			t.Fatal(err)
		}
		job.archive.manifest = changed
		if err := job.checkArchiveSource(ctx, stage); err == nil {
			t.Fatal("accepted different metadata transaction")
		}
	})
	db, err := bbolt.Open(cfg.MetadataPath(), 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte("meta")).Put([]byte("local_custody"), []byte("incomplete"))
	}), db.Close()); err != nil {
		t.Fatal(err)
	}
	before := custodySnapshot(t, cfg.Storage.DataDir)
	if _, err := RestoreBackup(ctx, cfg, archive, key, m.BackupID); err == nil || !reflect.DeepEqual(before, custodySnapshot(t, cfg.Storage.DataDir)) {
		t.Fatal("replaced unauthenticated destination")
	}
}

func TestLocalReviewRollbackFencesLateRotation(t *testing.T) {
	ctx := t.Context()
	_, src, dst, _, rec := migrationFixture(t)
	changeOK(t, localMigrate, src, dst, rec, "migrate")
	cfg := localCfg(t, dst)
	archive := filepath.Join(t.TempDir(), "old.hmbk")
	bk := localBytes(t, localTestKey(t))
	m, err := CreateBackup(ctx, cfg, dst, archive, bk)
	if err != nil {
		t.Fatal(err)
	}
	changeOK(t, localRotate, dst, "", rec, "rotate-1")
	if _, err := RestoreBackup(ctx, cfg, archive, bk, m.BackupID); err != nil {
		t.Fatal(err)
	}
	before := custodySnapshot(t, cfg.Storage.DataDir)
	if _, err := ChangeLocalCustody(ctx, localRotate, dst, "", rec, "rotate-1"); err == nil || !reflect.DeepEqual(before, custodySnapshot(t, cfg.Storage.DataDir)) {
		t.Fatal("late retry executed a second rotation after rollback")
	}
	changeOK(t, localRotate, dst, "", rec, "rotate-2")
	restartLocal(t, cfg)
}

func TestLocalReviewProviderObjects(t *testing.T) {
	ctx := t.Context()
	file, src, dst, primary, rec := migrationFixture(t)
	bootstrap, err := Bootstrap(ctx, file, BootstrapOptions{ProviderName: "test", ProviderType: domain.ProviderOpenAI, ProviderBaseURL: "https://mock.invalid/v1", ProviderModel: "demo", PublicModel: "chat", ProjectName: "lab", BillingMode: domain.BillingModeFree}, []byte("synthetic"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := openMetadataForTest(t, file)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	profile, _ := domain.DefaultProviderProfile(domain.ProviderOpenAI)
	resource := domain.ProviderResource{ID: "resp_test", Kind: domain.ResourceDeferredResponse, ProjectID: bootstrap.ProjectID, ProviderID: bootstrap.ProviderID, DeploymentID: bootstrap.DeploymentID, PublicModel: "chat", ProfileID: profile.ProfileID, InputObjectPath: "resp_test.input", CreationStatus: "completed", Status: domain.DeferredQueued, SubmittedAt: now, CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour)}
	_, putErr := store.PutProviderResource(ctx, resource, 0)
	if err := errors.Join(putErr, store.Close()); err != nil {
		t.Fatal(err)
	}
	key, err := vault.LoadMasterKey(file.Storage.MasterKey.File)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	v, err := vault.New(key)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	path := func(cfg config.Config) string {
		return filepath.Join(cfg.Storage.DataDir, "provider-objects", resource.InputObjectPath)
	}
	if err := os.MkdirAll(filepath.Dir(path(file)), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(cfg config.Config, role string) {
		sealed, err := v.EncryptResourceObject(resource.ID+":"+role, resource.ProjectID, []byte("queued synthetic input"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path(cfg), sealed, 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(cfg config.Config) {
		s, err := boltstore.OpenLocal(cfg.MetadataPath(), true)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		k, _, err := openLocalSlot(ctx, s, masterkey.KeySlotPrimary, cfg.Storage.MasterKey.Local.PrimaryFile)
		if err != nil {
			t.Fatal(err)
		}
		defer clear(k)
		restored, err := vault.New(k)
		if err != nil {
			t.Fatal(err)
		}
		defer restored.Close()
		plain, err := restored.DecryptResourceObject(resource.ID+":input", resource.ProjectID, localBytes(t, path(cfg)))
		defer clear(plain)
		if err != nil || string(plain) != "queued synthetic input" {
			t.Fatal("queued request did not survive", err)
		}
	}
	write(file, "content")
	if _, err := ChangeLocalCustody(ctx, localMigrate, src, dst, rec, "objects"); err == nil {
		t.Fatal("published unreadable input with the wrong object role")
	}
	write(file, "input")
	changeOK(t, localMigrate, src, dst, rec, "objects")
	local := localCfg(t, dst)
	check(local)
	if _, err := ChangeLocalCustody(ctx, localRotate, dst, "", rec, "rotate"); !errors.Is(err, errRetainedVaultCiphertext) {
		t.Fatal("rotation guard", err)
	}
	archive := filepath.Join(t.TempDir(), "b.hmbk")
	bk := localBytes(t, localTestKey(t))
	write(local, "content")
	if _, err := CreateBackup(ctx, local, dst, archive, bk); err == nil {
		t.Fatal("backed up unreadable object")
	}
	write(local, "input")
	m, err := CreateBackup(ctx, local, dst, archive, bk)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	target := local
	target.Storage.DataDir = filepath.Join(t.TempDir(), "target")
	target.Storage.MasterKey.Local = &config.LocalMasterKey{PrimaryFile: localTestKey(t)}
	if _, err := RestoreBackupWithOptions(ctx, target, archive, bk, m.BackupID, RestoreOptions{RecoveryKeyFile: rec, OperationID: "rescue"}); err != nil {
		t.Fatal(err)
	}
	check(target)
}
