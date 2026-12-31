package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/store/lock"
	"github.com/akz142857/Halro/internal/vault"
)

func installRoot(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	work := filepath.Join(base, "project: #test")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	t.Setenv("HOME", filepath.Join(base, "owner: #1"))
	t.Setenv("XDG_DATA_HOME", "")
	return base
}

func TestManagedInstallationAndRotation(t *testing.T) {
	base := installRoot(t)
	cfg, err := InstallDefault("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	key := cfg.Storage.MasterKey.File
	if !keypath.Managed(key) || !filepath.IsAbs(cfg.Storage.DataDir) || FileKeyRisk(cfg, "config.yaml") {
		t.Fatal("unexpected layout")
	}
	if _, err := os.Stat("master.key"); !os.IsNotExist(err) {
		t.Fatal("key left in working directory")
	}
	before, err := vault.LoadMasterKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"config.yaml", cfg.MetadataPath()} {
		raw, err := os.ReadFile(path)
		if err != nil || bytes.Contains(raw, before) {
			t.Fatalf("invalid file %s: %v", path, err)
		}
	}
	if _, err := InstallDefault("config.yaml"); err == nil {
		t.Fatal("installed twice")
	}
	if _, err := Doctor(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(base, "other.key")
	if err := vault.InitMasterKey(replacement); err != nil {
		t.Fatal(err)
	}
	if _, err := RotateMasterKey(context.Background(), cfg, replacement); err != nil {
		t.Fatal(err)
	}
	after, err := vault.LoadMasterKey(key)
	if err != nil || bytes.Equal(before, after) {
		t.Fatal("rotation did not replace the managed key", err)
	}
	if err := os.WriteFile("master.key", before, 0600); err != nil {
		t.Fatal(err)
	}
	if !FileKeyRisk(cfg, "config.yaml") {
		t.Fatal("legacy copy not reported")
	}
	if err := os.Rename("master.key", "master.key.previous"); err != nil {
		t.Fatal(err)
	}
	if !FileKeyRisk(cfg, "config.yaml") {
		t.Fatal("historical key copy not reported")
	}
	if err := os.Rename(key, key+".saved"); err != nil {
		t.Fatal(err)
	}
	if _, err := InitializeIfNeeded(cfg); err == nil {
		t.Fatal("missing key accepted")
	}
	if err := os.Rename(cfg.Storage.DataDir, cfg.Storage.DataDir+".saved"); err != nil {
		t.Fatal(err)
	}
	if _, err := InitializeIfNeeded(cfg); err == nil {
		t.Fatal("empty managed instance reinitialized")
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Fatal("replacement created")
	}
}

func TestManagedInstallRefusesResidueAndOverlap(t *testing.T) {
	for _, name := range []string{"master.key", "data", ".halro-restore-stage-old", ".halro-init-old", "config.yaml.before-migrate", "overlap", "missing-home", "busy"} {
		t.Run(name, func(t *testing.T) {
			installRoot(t)
			switch name {
			case "overlap":
				wd, _ := os.Getwd()
				t.Setenv("HOME", wd)
			case "missing-home":
				t.Setenv("HOME", "")
			case "busy":
				data, _ := filepath.Abs("data")
				guard, err := lock.AcquireInitialization(data)
				if err != nil {
					t.Fatal(err)
				}
				defer guard.Close()
			default:
				if err := os.WriteFile(name, []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := InstallDefault("config.yaml"); err == nil {
				t.Fatal("unsafe install allowed")
			}
			if _, err := os.Stat("config.yaml"); !os.IsNotExist(err) {
				t.Fatal("misleading config created")
			}
		})
	}
}

func TestFileKeyLocationWarningKeepsLegacyConfig(t *testing.T) {
	base := installRoot(t)
	cfgPath := filepath.Join(base, "configs", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, config.FirstRunTemplate(), 0400); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, config.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("master.key"); err != nil {
		t.Fatal("relative path no longer rooted at cwd")
	}
	report, err := DoctorWithOptions(context.Background(), cfg, DoctorOptions{ConfigPath: cfgPath})
	if err != nil || !report.Healthy {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(report)
	if !strings.Contains(string(raw), "master_key_location") {
		t.Fatal("legacy key location not reported")
	}
	key, err := vault.LoadMasterKey(cfg.Storage.MasterKey.File)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreateBackup(context.Background(), cfg, cfgPath, filepath.Join(base, "invalid.hmbk"), key); err == nil || !strings.Contains(err.Error(), "independent") {
		t.Fatal("master key reused as backup key", err)
	}
}

func TestExplicitInitMissingMountDoesNotReplaceMasterKey(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	path := cfg.Storage.MasterKey.File
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(cfg); err == nil {
		t.Fatal("explicit init accepted old volume")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("replacement key created")
	}
}

func TestManagedConcurrentInstall(t *testing.T) {
	installRoot(t)
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := InstallDefault("config.yaml"); results <- err }()
	}
	if a, b := <-results, <-results; (a == nil) == (b == nil) {
		t.Fatalf("expected a single install, got %v and %v", a, b)
	}
	cfg, err := config.Load("config.yaml", config.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Doctor(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
}

func TestManagedInitRefusesPreexistingDirectoryBeforeKeyCreation(t *testing.T) {
	installRoot(t)
	cfg, err := config.WriteDefault("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfg.Storage.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := Initialize(cfg); err == nil {
		t.Fatal("accepted an existing directory")
	}
	if _, err := os.Lstat(cfg.Storage.MasterKey.File); !os.IsNotExist(err) {
		t.Fatal("orphan key created")
	}
}

func TestManagedMissingBothMountsCannotBeRecreatedByIfNeeded(t *testing.T) {
	installRoot(t)
	cfg, err := InstallDefault("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{cfg.Storage.DataDir, filepath.Dir(cfg.Storage.MasterKey.File)} {
		if err := os.Rename(path, path+".offline"); err != nil {
			t.Fatal(err)
		}
	}
	if created, err := InitializeExplicitIfNeeded(cfg); err == nil || created {
		t.Fatal("init --if-needed replaced a managed installation")
	}
	for _, path := range []string{cfg.Storage.DataDir, cfg.Storage.MasterKey.File} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatal("created replacement state", path)
		}
	}
}

func TestFileIfNeededRejectsMismatchedMount(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Storage.MasterKey.File += ".other"
	if err := vault.InitMasterKey(cfg.Storage.MasterKey.File); err != nil {
		t.Fatal(err)
	}
	if _, err := InitializeExplicitIfNeeded(cfg); err == nil {
		t.Fatal("reported ready with a different key")
	}
}

func TestFileMaintenanceMissingDataDoesNotCreateDatabase(t *testing.T) {
	for _, op := range []string{"backup", "rotate"} {
		t.Run(op, func(t *testing.T) {
			cfg := testConfig(t)
			if err := Initialize(cfg); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(cfg.Storage.DataDir, cfg.Storage.DataDir+".offline"); err != nil {
				t.Fatal(err)
			}
			base := filepath.Dir(cfg.Storage.DataDir)
			other := filepath.Join(base, "other.key")
			if err := vault.InitMasterKey(other); err != nil {
				t.Fatal(err)
			}
			var err error
			if op == "backup" {
				_, err = CreateBackup(t.Context(), cfg, filepath.Join(base, "config.yaml"), filepath.Join(base, "backup.hmbk"), bytes.Repeat([]byte{5}, 32))
			} else {
				_, err = RotateMasterKey(t.Context(), cfg, other)
			}
			if err == nil {
				t.Fatal("accepted missing data volume")
			}
			if _, err := os.Lstat(cfg.Storage.DataDir); !os.IsNotExist(err) {
				t.Error("unexpected replacement data directory")
			}
		})
	}
}

func TestFileRotationPreflightKeepsOriginalGeneration(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write through mode bits")
	}
	cfg := testConfig(t)
	private := filepath.Join(filepath.Dir(cfg.Storage.DataDir), "keys")
	cfg.Storage.MasterKey.File = filepath.Join(private, "master.key")
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(filepath.Dir(private), "replacement.key")
	if err := vault.InitMasterKey(other); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(private, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(private, 0700)
	if _, err := RotateMasterKey(t.Context(), cfg, other); err == nil {
		t.Fatal("accepted non-writable key directory")
	}
	if _, err := Doctor(t.Context(), cfg); err != nil {
		t.Fatal("failed rotation left original generation unusable", err)
	}
}

func TestBackupKeyCreationRequiresSeparateCustody(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "instance")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	cfg := config.Default()
	cfg.Storage.MasterKey.File = filepath.Join(base, "masters", "master.key")
	output := filepath.Join(base, "archives", "test.hmbk")
	create := func(path string) error { return createBackupKey(cfg, "config.yaml", output, path) }
	for _, path := range []string{"backup.key", filepath.Join(work, "new", "backup.key"), filepath.Join(base, "masters", "bk"), filepath.Join(base, "archives", "bk")} {
		if err := create(path); err == nil {
			t.Fatalf("accepted unsafe key location: %s", path)
		}
	}
	key := filepath.Join(base, "separate", "backup.key")
	if err := create(key); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(key)
	if err != nil || len(before) != 32 {
		t.Fatal("invalid backup key", err)
	}
	if err := create(key); err == nil {
		t.Fatal("replaced existing backup key")
	}
	after, err := os.ReadFile(key)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("changed backup key", err)
	}
}

func TestRestorePublicationGuardsRenameGapAndRechecksGeneration(t *testing.T) {
	cfg := testConfig(t)
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	live, err := lock.Acquire(cfg.Storage.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if unexpected, err := lockRestorePublication(t.Context(), cfg, "other-generation"); err == nil {
		unexpected.Close()
		t.Fatal("stale restore could publish")
	}
	key, err := vault.LoadMasterKey(cfg.Storage.MasterKey.File)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	guard, err := lockRestorePublication(t.Context(), cfg, keyFingerprint(key))
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	if err := os.Rename(cfg.Storage.DataDir, cfg.Storage.DataDir+".previous"); err != nil {
		t.Fatal(err)
	}
	if contender, err := lock.Acquire(cfg.Storage.DataDir); err == nil {
		contender.Close()
		t.Fatal("writer entered publication gap")
	}
	if _, err := os.Stat(cfg.Storage.DataDir); !os.IsNotExist(err) {
		t.Fatal("writer created an empty directory")
	}
}

func TestBackupEnrollmentWaitsForExclusiveAccess(t *testing.T) {
	base := installRoot(t)
	cfg, err := InstallDefault("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(base, "backup-keys", "first.key")
	create := func() error {
		_, err := CreateBackupWithOptions(t.Context(), cfg, "config.yaml", "copy.hmbk", nil, CreateBackupOptions{NewKeyFile: key})
		return err
	}
	held, err := lock.Acquire(cfg.Storage.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := create(); err == nil {
		t.Fatal("live backup accepted")
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Fatal("published key without an exclusive lock")
	}
	held.Close()
	if err := create(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(raw)
	if _, err := VerifyBackup("copy.hmbk", raw); err != nil {
		t.Fatal(err)
	}
}
