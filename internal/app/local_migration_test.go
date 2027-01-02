package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/store/lock"
)

func migrationFixture(t *testing.T) (config.Config, string, string, string, string) {
	t.Helper()
	root := t.TempDir()
	file := localTestKey(t)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	primary, recovery := localTestKey(t), localTestKey(t)
	base := string(localBytes(t, "../config/testdata/releases/v0.21.2.yaml"))
	base = strings.NewReplacer("./data", filepath.Join(root, "data"), "halro.db", "custom.db").Replace(base)
	source, target := filepath.Join(root, "file.yaml"), filepath.Join(root, "local.yaml")
	for path, value := range map[string]string{
		source: strings.Replace(base, "./master.key", file, 1),
		target: strings.Replace(base, "mode: file\n    file: ./master.key", "mode: local\n    local: {primary_file: "+primary+"}", 1),
	} {
		if err := os.WriteFile(path, []byte(value), 0400); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(source, config.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	return cfg, source, target, primary, recovery
}

func TestLocalMigrationReadOnlyWithHistoricalFileAndRotations(t *testing.T) {
	cfg, source, target, primary, recovery := migrationFixture(t)
	root := filepath.Dir(source)
	before := custodySnapshot(t, root)
	plan, err := PlanLocalMigration(t.Context(), source, target, "")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.DryRun || !plan.SeedInstanceID || plan.InstanceID != "" || plan.KeyVersion != 1 || plan.Recovery != "not_supplied" || plan.CandidateBytes == 0 {
		t.Fatalf("unexpected plan %+v", plan)
	}
	if !reflect.DeepEqual(before, custodySnapshot(t, root)) {
		t.Fatal("seeded or mutated File")
	}
	r, err := Open(t.Context(), cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	first, err := PlanLocalMigration(t.Context(), source, target, recovery)
	if err != nil || first.InstanceID == "" {
		t.Fatalf("missing original id: %+v %v", first, err)
	}
	for range 2 {
		if _, err := RotateMasterKey(t.Context(), cfg, localTestKey(t)); err != nil {
			t.Fatal(err)
		}
	}
	before = custodySnapshot(t, root)
	plan, err = PlanLocalMigration(t.Context(), source, target, recovery)
	if err != nil {
		t.Fatal(err)
	}
	if plan.SeedInstanceID || plan.InstanceID != first.InstanceID || plan.KeyVersion != 3 || plan.Generation != 1 || plan.Recovery != "material_checked" {
		t.Fatalf("unexpected plan %+v", plan)
	}
	if !reflect.DeepEqual(before, custodySnapshot(t, root)) {
		t.Fatal("plan changed source")
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{cfg.Storage.MasterKey.File, primary, recovery} {
		if bytes.Contains(raw, []byte(path)) || bytes.Contains(raw, []byte(keyFingerprint(localBytes(t, path)))) {
			t.Fatal("report included key identifiers")
		}
	}
}

func TestLocalMigrationRefusesUnsafeSources(t *testing.T) {
	for _, name := range []string{"writer", "publisher", "ha", "wrong-file", "duplicate-primary", "duplicate-recovery", "no-recovery-mount", "changed-config", "missing-lock", "damaged-audit", "bridge", "missing-bucket", "pending-epoch"} {
		t.Run(name, func(t *testing.T) {
			cfg, source, target, primary, recovery := migrationFixture(t)
			data := cfg.Storage.DataDir
			var err error
			switch name {
			case "writer", "publisher":
				acquire := lock.Acquire
				if name == "publisher" {
					acquire = lock.AcquireInitialization
				}
				var l *lock.Lock
				l, err = acquire(data)
				if err == nil {
					defer l.Close()
				}
			case "ha":
				err = os.Mkdir(filepath.Join(data, "cluster"), 0700)
			case "wrong-file":
				err = os.WriteFile(cfg.Storage.MasterKey.File, localBytes(t, localTestKey(t)), 0600)
			case "duplicate-primary":
				err = os.WriteFile(primary, localBytes(t, cfg.Storage.MasterKey.File), 0600)
			case "duplicate-recovery":
				err = os.WriteFile(recovery, localBytes(t, primary), 0600)
			case "no-recovery-mount":
				err = os.Remove(recovery)
			case "changed-config":
				path := target + ".changed"
				err = os.WriteFile(path, bytes.Replace(localBytes(t, target), []byte("8080"), []byte("8888"), 1), 0400)
				target = path
			case "missing-lock":
				err = os.Remove(filepath.Join(data, ".halro.lock"))
			case "damaged-audit":
				err = os.WriteFile(cfg.AuditPath(), []byte{1}, 0600)
			case "missing-bucket", "pending-epoch":
				err = damageCustodyProjection(cfg, name)
			case "bridge":
				stop := errors.New("stop after key publication")
				_, err = rotateMasterKeyWithHook(t.Context(), cfg, localTestKey(t), nil, func(step string) error {
					if step == "after_master_key_publish" {
						return stop
					}
					return nil
				})
				if !errors.Is(err, stop) {
					t.Fatal("failed to stage a live rotation bridge", err)
				}
				err = nil
			}
			if err != nil {
				t.Fatal(err)
			}
			before := custodySnapshot(t, filepath.Dir(source))
			if _, err := PlanLocalMigration(t.Context(), source, target, recovery); err == nil {
				t.Fatal("unsafe migration allowed")
			} else if strings.Contains(err.Error(), primary) || strings.Contains(err.Error(), recovery) || strings.Contains(err.Error(), cfg.Storage.MasterKey.File) {
				t.Fatal("exposed key location")
			}
			if !reflect.DeepEqual(before, custodySnapshot(t, filepath.Dir(source))) {
				t.Fatal("refusal mutated source")
			}
		})
	}
}
