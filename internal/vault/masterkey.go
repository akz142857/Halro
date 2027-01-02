//go:build darwin || linux

package vault

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/akz142857/Halro/internal/durable"
	"github.com/akz142857/Halro/internal/keypath"
)

const MasterKeySize = 32

func InitMasterKey(path string) error {
	key := make([]byte, MasterKeySize)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("generate master key: %w", err)
	}
	defer clear(key)

	if keypath.Managed(path) {
		return keypath.Create(path, key)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create master key directory: %w", err)
	}
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, syscall.EEXIST) {
			// Two situations produce this, and they need opposite actions: a
			// second init against a working instance (nothing to do), or a key
			// left behind by an earlier attempt whose data directory never got
			// written — a container start that failed after the key was
			// created. Naming the path and both readings keeps the operator
			// from deleting a key that is still the only way into their data.
			return fmt.Errorf("master key already exists at %s: if this instance is already initialized there is nothing to do; if the data directory is empty this key is from an earlier attempt and must be kept with it — never delete a Master Key that any data directory or backup was written under", path)
		}
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			return fmt.Errorf("create master key at %s: %w (the directory must be writable by the user Halro runs as; in a container that is the --user uid, not the host user that created the mount)", path, err)
		}
		return fmt.Errorf("create master key: %w", err)
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		syscall.Close(fd)
		return errors.New("create master key file handle")
	}
	ok := false
	defer func() {
		file.Close()
		if !ok {
			os.Remove(path)
		}
	}()
	if _, err := file.Write(key); err != nil {
		return fmt.Errorf("write master key: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync master key: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close master key: %w", err)
	}
	if err := durable.SyncDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	ok = true
	return nil
}

func LoadMasterKey(path string) ([]byte, error) {
	if keypath.Managed(path) {
		return loadPrivateKey(path, false)
	}
	return loadLegacyMasterKey(path)
}

// LoadPrivateKey enforces managed key ownership, single-link and directory
// requirements regardless of the operator's chosen filename. Local
// provisioning is stricter than historical managed File permissions.
func LoadPrivateKey(path string) ([]byte, error) {
	return loadPrivateKey(path, true)
}

func loadPrivateKey(path string, local bool) ([]byte, error) {
	dir, err := keypath.PrivateDir(path, false)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	f, err := openManaged(dir, path)
	if err != nil {
		return nil, err
	}
	if local {
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		if info.Mode() != 0400 && info.Mode() != 0600 {
			f.Close()
			return nil, errors.New("local key requires mode 0400 or 0600")
		}
	}
	return readMasterKey(f)
}

func loadLegacyMasterKey(path string) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open master key: %w", err)
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		syscall.Close(fd)
		return nil, errors.New("open master key file handle")
	}
	return readMasterKey(file)
}

func readMasterKey(file *os.File) ([]byte, error) {
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat master key: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("master key must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("master key permissions must not grant group or other access")
	}
	if info.Size() != MasterKeySize {
		return nil, fmt.Errorf("master key must be exactly %d bytes", MasterKeySize)
	}
	key := make([]byte, MasterKeySize)
	if _, err := io.ReadFull(file, key); err != nil {
		clear(key)
		return nil, fmt.Errorf("read master key: %w", err)
	}
	return key, nil
}

// ReplaceMasterKey atomically publishes a caller-supplied key beside the
// current key. The caller must first make all encrypted state readable by the
// new key and retain a crash-recovery bridge for the old key.
func ReplaceMasterKey(path string, key []byte) error {
	if len(key) != MasterKeySize {
		return fmt.Errorf("master key must be exactly %d bytes", MasterKeySize)
	}
	if keypath.Managed(path) {
		return replaceManaged(path, key)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect current master key: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("current master key must be a regular non-symlink file")
	}
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, ".halro-master-key-*")
	if err != nil {
		return fmt.Errorf("create replacement master key: %w", err)
	}
	temporaryPath := temporary.Name()
	published := false
	defer func() {
		temporary.Close()
		if !published {
			os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0o600); err != nil {
		return fmt.Errorf("set replacement master key permissions: %w", err)
	}
	if _, err := temporary.Write(key); err != nil {
		return fmt.Errorf("write replacement master key: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		return fmt.Errorf("sync replacement master key: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close replacement master key: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("publish replacement master key: %w", err)
	}
	if err := durable.SyncDirectory(directory); err != nil {
		return err
	}
	published = true
	return nil
}
