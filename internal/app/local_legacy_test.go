package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/akz142857/Halro/internal/masterkey"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
)

// Set HALRO_LEGACY_BINARY to a trusted pre-Local halro executable. This test
// uses only synthetic instances. In particular the matching raw File key
// below models a retained pre-migration key, never an operator's real key.
func TestLocalCustodyLegacyBinary(t *testing.T) {
	bin := os.Getenv("HALRO_LEGACY_BINARY")
	if bin == "" {
		t.Skip("set HALRO_LEGACY_BINARY for cross-version checks")
	}
	if !filepath.IsAbs(bin) {
		t.Fatal("use an absolute binary path")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "data")
	home := t.TempDir()
	run := func(refuse bool, args ...string) []byte {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "HOME="+home, "XDG_DATA_HOME="+home)
		cmd.Stdin = bytes.NewBufferString("Synthetic-local-test-passphrase-740!")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if ctx.Err() != nil || (err != nil) != refuse {
			t.Fatalf("%v: expected refusal %t, err %v, stderr %s", args, refuse, err, stderr.String())
		}
		if refuse && (bytes.Contains(stderr.Bytes(), []byte("flag provided but not defined")) || bytes.Contains(stderr.Bytes(), []byte("panic:"))) {
			t.Fatalf("unexpected refusal %v: %s", args, stderr.String())
		}
		if refuse {
			if !bytes.Contains(stderr.Bytes(), []byte("is a directory")) && !bytes.Contains(stderr.Bytes(), []byte("schema version")) {
				t.Fatalf("unexpected rejection for %v: %s", args, stderr.String())
			}
			t.Logf("%s refused at lock or schema gate", args[0])
		}
		return out
	}
	var version struct{ Build struct{ Version string } }
	if err := json.Unmarshal(run(false, "version"), &version); err != nil {
		t.Fatal(err)
	}
	t.Log(version.Build.Version)
	base := localBytes(t, "../config/testdata/releases/v0.21.2.yaml")
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "config.yaml"), base)
	run(false, "config", "check")
	run(false, "init")
	backupKey := localTestKey(t)
	args := []string{"--key-file", backupKey}
	run(false, append([]string{"backup", "create", "--output", "old.hmbk"}, args...)...)
	var manifest struct {
		ID string `json:"backup_id"`
	}
	if err := json.Unmarshal(run(false, append([]string{"backup", "verify", "--file", "old.hmbk"}, args...)...), &manifest); err != nil || manifest.ID == "" {
		t.Fatal("baseline backup not verified", err)
	}
	if err := os.Rename(dir, filepath.Join(root, "previous")); err != nil {
		t.Fatal(err)
	}
	cfg, path, recovery := localFixture(t)
	cfg.Storage.DataDir = dir
	if _, err := InitializeLocal(t.Context(), cfg, path, recovery, false); err != nil {
		t.Fatal(err)
	}
	snapshot := func() map[string][32]byte {
		files := map[string][32]byte{}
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
	before := snapshot()
	check := func(args ...string) {
		t.Helper()
		run(true, args...)
		if !reflect.DeepEqual(before, snapshot()) {
			t.Fatalf("legacy command changed local state: %v", args)
		}
	}
	// The old restore owns a valid archive, backup key and matching old
	// File key. It must fail even though it never opens the live database.
	check("restore", "--file", "old.hmbk", "--key-file", backupKey, "--confirm-backup-id", manifest.ID)
	s, err := boltstore.OpenLocal(cfg.MetadataPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := openLocalSlot(t.Context(), s, masterkey.KeySlotPrimary, cfg.Storage.MasterKey.Local.PrimaryFile)
	if err := errors.Join(err, s.Close()); err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	write(filepath.Join(root, "master.key"), key)
	// Pre-P0 --if-needed only inspected file presence. It can report
	// unchanged without authenticating anything. Require byte equality.
	if version.Build.Version == "v0.21.2" || version.Build.Version == "v0.22.0" {
		if out := run(false, "init", "--if-needed"); !bytes.Contains(out, []byte("unchanged")) || !reflect.DeepEqual(before, snapshot()) {
			t.Fatal("pre-P0 presence check changed state")
		}
	} else {
		check("init", "--if-needed")
	}
	for _, args := range [][]string{
		{"init"}, {"start"}, {"serve"}, {"admin", "bootstrap"}, {"admin", "reset-password"}, {"admin", "reset-mfa"},
		{"key", "rotate", "--new-key-file", localTestKey(t)}, {"key", "create", "--project-id", "test", "--name", "test"},
		{"backup", "create", "--key-file", backupKey, "--output", "blocked.hmbk"},
		{"ledger", "seal"}, {"usage", "compact"}, {"usage", "rebuild-summary"}, {"pricing", "migrate", "--dry-run", "--report", "report.json"}, {"route", "suspensions"},
	} {
		check(args...)
	}
	if _, err := os.Stat(filepath.Join(root, "blocked.hmbk")); !os.IsNotExist(err) {
		t.Fatal("legacy backup was created")
	}
	// Model a copy tool dropping the hidden directory. The DB still has
	// its own minimum reader fence even with the matching plaintext key.
	if err := os.Rename(filepath.Join(dir, ".halro.lock"), filepath.Join(root, "saved-lock")); err != nil {
		t.Fatal(err)
	}
	previous := sha256.Sum256(localBytes(t, cfg.MetadataPath()))
	run(true, "admin", "bootstrap")
	if previous != sha256.Sum256(localBytes(t, cfg.MetadataPath())) {
		t.Fatal("schema fence failed")
	}
}
