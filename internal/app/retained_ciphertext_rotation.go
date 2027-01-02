package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/akz142857/Halro/internal/config"
	"github.com/akz142857/Halro/internal/durable"
	boltstore "github.com/akz142857/Halro/internal/store/bolt"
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

// RotateMasterKeyWithPurge removes retained ciphertext after the replacement
// key is validated, under the same offline lock as the rotation.
func RotateMasterKeyWithPurge(ctx context.Context, cfg config.Config, newKeyFile, operationID string) (KeyRotationResult, RetainedCiphertextPurgeResult, error) {
	var purged RetainedCiphertextPurgeResult
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeLocal {
		return KeyRotationResult{}, purged, errors.New("Local rotation refuses automatic deletion of retained ciphertext")
	}
	if cfg.Storage.MasterKey.Mode == config.MasterKeyModeKeySlots {
		if newKeyFile != "" {
			return KeyRotationResult{}, purged, errors.New("key_slots rotate does not accept a replacement key file")
		}
		ctx = withKMSAuditRecorder(ctx, &kmsAuditRecorder{})
		result, err := rotateKMSMasterKeyWithOptions(ctx, cfg, kmsRotationOptions{operationID: operationID, purge: &purged})
		return result, purged, err
	}
	if newKeyFile == "" || operationID != "" {
		return KeyRotationResult{}, purged, errors.New("file rotate requires a replacement key file and no operation ID")
	}
	result, err := rotateMasterKeyWithHook(ctx, cfg, newKeyFile, &purged, nil)
	return result, purged, err
}

func purgeRetainedCiphertext(ctx context.Context, cfg config.Config, store *boltstore.Store, result *RetainedCiphertextPurgeResult) error {
	resources, err := store.ListProviderResources(ctx)
	if err != nil {
		return fmt.Errorf("list provider resources for retained ciphertext purge: %w", err)
	}
	var refs []boltstore.ProviderResourceRef
	for _, resource := range resources {
		if resource.ObjectPath != "" || resource.InputObjectPath != "" {
			refs = append(refs, boltstore.ProviderResourceRef{ProjectID: resource.ProjectID, ID: resource.ID})
		}
	}
	result.ProviderResourceRowsRemoved, err = store.DeleteProviderResourcesBatch(ctx, refs)
	if err != nil {
		return fmt.Errorf("delete local-object provider resources: %w", err)
	}
	result.FailureFilesRemoved, err = purgeRetainedDirectoryFiles(ctx, filepath.Join(cfg.Storage.DataDir, "failures"))
	if err != nil {
		return fmt.Errorf("purge failure captures: %w", err)
	}
	result.ProviderObjectFilesRemoved, err = purgeRetainedDirectoryFiles(ctx, filepath.Join(cfg.Storage.DataDir, "provider-objects"))
	if err != nil {
		return fmt.Errorf("purge provider objects: %w", err)
	}
	return nil
}

func purgeRetainedDirectoryFiles(ctx context.Context, root string) (int, error) {
	removed := 0
	var dirs []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if path == root && errors.Is(walkErr, os.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if path == root {
			return fmt.Errorf("expected a directory at %s", root)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed++
		return nil
	})
	if err != nil {
		return removed, err
	}
	for _, dir := range dirs {
		if err := durable.SyncDirectory(dir); err != nil {
			return removed, err
		}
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
