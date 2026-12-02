package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/akz142857/Halro/internal/config"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
	"github.com/akz142857/Halro/internal/store/lock"
)

var errRetainedVaultCiphertext = errors.New("retained Vault ciphertext prevents Master Key rotation")

// RetainedCiphertextPurgeResult records what an explicit emergency purge
// removed prior to Master Key rotation.
type RetainedCiphertextPurgeResult struct {
	FailureFilesRemoved         int `json:"failure_files_removed"`
	ProviderObjectFilesRemoved  int `json:"provider_object_files_removed"`
	ProviderResourceRowsRemoved int `json:"provider_resource_rows_removed"`
}

// refuseRotationWithRetainedCiphertext is the fail-closed boundary used until
// Master Key rotation can publish metadata and every retained object directory
// as one recoverable generation. Rotating only metadata would strand captures,
// queued inputs and locally held results under the retired key.
func refuseRotationWithRetainedCiphertext(cfg config.Config) error {
	for _, target := range []struct {
		name string
		path string
	}{
		{name: "failure captures", path: filepath.Join(cfg.Storage.DataDir, "failures")},
		{name: "provider objects", path: filepath.Join(cfg.Storage.DataDir, "provider-objects")},
	} {
		present, err := retainedDirectoryHasObjects(target.path)
		if err != nil {
			return fmt.Errorf("inspect %s before Master Key rotation: %w", target.name, err)
		}
		if present {
			return fmt.Errorf("%w: %s are still present; let their retention lifecycle remove them or run `halro key rotate --purge-retained-ciphertext` for an emergency rotation", errRetainedVaultCiphertext, target.name)
		}
	}
	return nil
}

// PurgeRetainedCiphertext explicitly removes retained Vault-encrypted failure
// captures and locally held provider objects (along with metadata rows naming
// those local object files) while holding the offline data-directory lock,
// unblocking emergency Master Key rotation without waiting up to 30 days.
func PurgeRetainedCiphertext(ctx context.Context, cfg config.Config) (RetainedCiphertextPurgeResult, error) {
	if err := ctx.Err(); err != nil {
		return RetainedCiphertextPurgeResult{}, err
	}
	dataLock, err := lock.Acquire(cfg.Storage.DataDir)
	if err != nil {
		return RetainedCiphertextPurgeResult{}, fmt.Errorf("acquire offline retained ciphertext purge lock: %w", err)
	}
	defer dataLock.Close()

	var result RetainedCiphertextPurgeResult
	if _, statErr := os.Stat(cfg.MetadataPath()); statErr == nil {
		store, err := boltstore.Open(cfg.MetadataPath())
		if err != nil {
			return RetainedCiphertextPurgeResult{}, fmt.Errorf("open metadata store for retained ciphertext purge: %w", err)
		}
		resources, listErr := store.ListProviderResources(ctx)
		if listErr != nil {
			_ = store.Close()
			return RetainedCiphertextPurgeResult{}, fmt.Errorf("list provider resources for retained ciphertext purge: %w", listErr)
		}
		var refs []boltstore.ProviderResourceRef
		for _, rec := range resources {
			if rec.ObjectPath != "" || rec.InputObjectPath != "" {
				refs = append(refs, boltstore.ProviderResourceRef{ProjectID: rec.ProjectID, ID: rec.ID})
			}
		}
		if len(refs) > 0 {
			deleted, delErr := store.DeleteProviderResourcesBatch(ctx, refs)
			if delErr != nil {
				_ = store.Close()
				return RetainedCiphertextPurgeResult{}, fmt.Errorf("delete local-object provider resources: %w", delErr)
			}
			result.ProviderResourceRowsRemoved = deleted
		}
		if err := store.Close(); err != nil {
			return RetainedCiphertextPurgeResult{}, err
		}
	}

	var removeErr error
	result.FailureFilesRemoved, removeErr = purgeRetainedDirectoryFiles(filepath.Join(cfg.Storage.DataDir, "failures"))
	if removeErr != nil {
		return result, fmt.Errorf("purge failure captures: %w", removeErr)
	}
	result.ProviderObjectFilesRemoved, removeErr = purgeRetainedDirectoryFiles(filepath.Join(cfg.Storage.DataDir, "provider-objects"))
	if removeErr != nil {
		return result, fmt.Errorf("purge provider objects: %w", removeErr)
	}
	return result, nil
}

func purgeRetainedDirectoryFiles(root string) (int, error) {
	removed := 0
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed++
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return removed, err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
	return removed, nil
}

func retainedDirectoryHasObjects(root string) (bool, error) {
	present := false
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root || entry.IsDir() {
			return nil
		}
		present = true
		return fs.SkipAll
	})
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return present, err
}
