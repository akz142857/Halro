//go:build darwin || linux

package lock

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

var ErrAlreadyLocked = errors.New("data directory is already locked by another process")

type Lock struct {
	file *os.File
}

// This second, visible marker survives copies that omit dotfiles. Keep it
// outside the operator-configurable metadata filename namespace. It never
// authorizes Local access: only a sealed database and intact lock do.
const LocalMarker = "audit/halro-local-custody-v1"

func RejectLocal(dataDir string) error {
	for _, name := range []string{".halro.lock", LocalMarker} {
		info, err := os.Lstat(filepath.Join(dataDir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if name == LocalMarker || info.IsDir() {
			return errors.New("local custody data requires the matching Local configuration and complete lock directory")
		}
	}
	return nil
}

func openLock(path string, flags int, allowDirectory bool) (*os.File, error) {
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !(allowDirectory && info.IsDir()) && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1) {
		err = errors.New("expected a regular lock file with a single link")
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func Acquire(dataDir string) (*Lock, error) {
	publication, err := acquireFile(publicationLockPath(dataDir), "publication")
	if err != nil {
		return nil, err
	}
	defer publication.Close()
	if err := RejectLocal(dataDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	path := filepath.Join(dataDir, ".halro.lock")
	file, err := openLock(path, os.O_CREATE|os.O_RDWR, false)
	if err != nil {
		return nil, fmt.Errorf("open data lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrAlreadyLocked
		}
		return nil, fmt.Errorf("acquire data lock: %w", err)
	}
	if err = file.Truncate(0); err == nil {
		if _, err = fmt.Fprintf(file, "%d\n", os.Getpid()); err == nil {
			err = file.Sync()
		}
	}
	if err != nil {
		syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		file.Close()
		return nil, fmt.Errorf("write data lock: %w", err)
	}
	return &Lock{file: file}, nil
}

// AcquireInitialization serializes creation and atomic publication of a new
// data directory without creating that directory first. Normal writers briefly
// take the same sibling guard before opening .halro.lock, so they cannot
// race the final directory rename.
func AcquireInitialization(dataDir string) (*Lock, error) {
	return acquireFile(publicationLockPath(dataDir), "initialization publication")
}

func publicationLockPath(dataDir string) string {
	digest := sha256.Sum256([]byte(filepath.Clean(dataDir)))
	return filepath.Join(filepath.Dir(dataDir), fmt.Sprintf(".halro-publication-%x.lock", digest[:8]))
}

func acquireFile(path, purpose string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create %s lock directory: %w", purpose, err)
	}
	file, err := openLock(path, os.O_CREATE|os.O_RDWR, false)
	if err != nil {
		return nil, fmt.Errorf("open %s lock: %w", purpose, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrAlreadyLocked
		}
		return nil, fmt.Errorf("acquire %s lock: %w", purpose, err)
	}
	return &Lock{file: file}, nil
}

// AcquireExistingReadOnly coordinates with the normal writer lock without
// creating, truncating, or rewriting the lock file. Initialized data
// directories always contain this file.
func AcquireExistingReadOnly(dataDir string) (*Lock, error) {
	return acquireReadOnly(filepath.Join(dataDir, ".halro.lock"), true)
}

// AcquireExistingPublication never creates a sibling file during inspection.
// Older File installations may have only an instance lock.
func AcquireExistingPublication(dataDir string) (*Lock, error) {
	return acquireReadOnly(publicationLockPath(dataDir), false)
}

func acquireReadOnly(path string, allowDirectory bool) (*Lock, error) {
	file, err := openLock(path, os.O_RDONLY, allowDirectory)
	if err != nil {
		return nil, fmt.Errorf("open existing data lock read-only: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrAlreadyLocked
		}
		return nil, fmt.Errorf("acquire existing data lock read-only: %w", err)
	}
	current, err := os.Lstat(path)
	held, statErr := file.Stat()
	if err != nil || statErr != nil || !os.SameFile(current, held) {
		file.Close()
		return nil, errors.New("lock identity changed during inspection")
	}
	return &Lock{file: file}, nil
}

func (l *Lock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	l.file = nil
	return errors.Join(unlockErr, closeErr)
}
