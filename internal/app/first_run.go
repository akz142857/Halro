package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/durable"
	"github.com/akz142857/Halro/internal/keypath"
	"github.com/akz142857/Halro/internal/store/lock"
)

// InstallDefault is the only automatic creation path for managed file keys.
// Only the process that published the configuration can use this grant.
func InstallDefault(path string) (config.Config, error) {
	var empty config.Config
	data, err := filepath.Abs("data")
	if err != nil {
		return empty, err
	}
	guard, err := lock.AcquireInitialization(data)
	if err != nil {
		return empty, err
	}
	defer guard.Close()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return empty, err
		}
		return empty, errors.New("configuration appeared during setup; retry start with the existing configuration")
	}
	roots := []string{"."}
	configDir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return empty, err
	}
	if pathWithin(configDir, data) {
		return empty, errors.New("keep config outside the data directory")
	}
	if configDir != filepath.Dir(data) {
		roots = append(roots, configDir)
	}
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return empty, err
		}
		for _, entry := range entries {
			n := entry.Name()
			if n == "data" || strings.HasPrefix(n, "data.pre-") || n == "master.key" || strings.HasPrefix(n, "master.key.") ||
				strings.HasPrefix(n, ".halro-restore-") || strings.HasPrefix(n, ".halro-pre-restore-") ||
				strings.HasPrefix(n, ".halro-init-") || strings.HasPrefix(n, ".halro-kms-init-") ||
				n == filepath.Base(path)+".before-migrate" {
				return empty, errors.New("existing instance files found without configuration; check the working directory and mounts, then restore the original config and matching master key")
			}
		}
	}
	cfg, err := config.WriteDefault(path)
	if err != nil {
		return empty, err
	}
	if cfg.Storage.DataDir != data || cfg.Storage.MasterKey.Mode != config.MasterKeyModeFile || cfg.Replication != nil || !keypath.Managed(cfg.Storage.MasterKey.File) {
		return empty, errors.New("first-run configuration changed during installation")
	}
	if err := keypath.Outside(cfg.Storage.MasterKey.File, ".", configDir, data); err != nil {
		return empty, err
	}
	if err := publishManaged(cfg); err != nil {
		return empty, fmt.Errorf("setup incomplete; keep the configuration and key, check the mounts and restore matching data before retrying: %w", err)
	}
	return cfg, nil
}

func publishManaged(cfg config.Config) error {
	if _, err := os.Lstat(cfg.Storage.DataDir); !errors.Is(err, os.ErrNotExist) {
		return errors.New("managed installation requires an absent data directory; check the parent volume before creating a key")
	}
	parent := filepath.Dir(cfg.Storage.DataDir)
	root, err := os.MkdirTemp(parent, ".halro-init-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	staged := cfg
	staged.Storage.DataDir = filepath.Join(root, "data")
	if err := initializeFile(staged); err != nil {
		return err
	}
	if err := verifyFileBinding(context.Background(), staged); err != nil {
		return err
	}
	for _, dir := range []string{filepath.Dir(staged.LedgerPath()), filepath.Dir(staged.AuditPath()), staged.Storage.DataDir, root} {
		if err := durable.SyncDirectory(dir); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(cfg.Storage.DataDir); !errors.Is(err, os.ErrNotExist) {
		return errors.New("refusing to replace a live data directory")
	}
	if err := os.Rename(staged.Storage.DataDir, cfg.Storage.DataDir); err != nil {
		return err
	}
	return durable.SyncDirectory(parent)
}

const FileKeyWarning = "The master key or a previous copy may be in the instance tree. Stop Halro, verify a separate backup, then move the key outside the working and config directories. See docs/guides/backup-restore.md."

func FileKeyRisk(cfg config.Config, configPath string) bool {
	if cfg.Storage.MasterKey.Mode != config.MasterKeyModeFile || cfg.Storage.MasterKey.File == "" {
		return false
	}
	roots := []string{".", cfg.Storage.DataDir}
	if configPath != "" {
		roots = append(roots, filepath.Dir(configPath))
	}
	if keypath.Outside(cfg.Storage.MasterKey.File, roots...) != nil {
		return true
	}
	for _, root := range roots {
		if hasLegacyKey(root) {
			return true
		}
	}
	return false
}

// Check common historical filenames, without opening any secret or
// recursively inspecting the operator's files.
func hasLegacyKey(root string) bool {
	dir, err := os.Open(root)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer dir.Close()
	for {
		names, err := dir.Readdirnames(64)
		for _, name := range names {
			if name == "master.key" || strings.HasPrefix(name, "master.key.") {
				return true
			}
		}
		if err != nil {
			return !errors.Is(err, io.EOF)
		}
	}
}
