// Package keypath separates first-run key custody from the instance tree.
// Explicit legacy file paths retain their original resolution semantics.
package keypath

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const prefix = "managed-v1-"

func Managed(path string) bool {
	dir := filepath.Dir(path)
	id, ok := strings.CutPrefix(filepath.Base(dir), prefix)
	if !ok || len(id) != 32 || filepath.Base(path) != "master.key" || filepath.Base(filepath.Dir(dir)) != "halro-keys" {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func New() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", errors.New("set an absolute HOME or configure an external storage.master_key.file")
	}
	base := filepath.Join(home, ".local", "share")
	if runtime.GOOS == "darwin" {
		base = filepath.Join(home, "Library", "Application Support")
	} else if x := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(x) {
		base = x
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return filepath.Join(base, "halro-keys", prefix+hex.EncodeToString(id[:]), "master.key"), nil
}

// Outside checks directory identities as well as path names (including aliases
// of an existing parent on case-insensitive volumes). A path may not exist yet.
func Outside(path string, roots ...string) error {
	candidate, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// An alias can point directly at a descendant, skipping the protected
	// root in the lexical ancestor chain. Resolve the existing prefix once.
	parent := filepath.Dir(candidate)
	for {
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			parent = resolved
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(parent) == parent {
			return err
		}
		parent = filepath.Dir(parent)
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			return err
		}
		if rel, err := filepath.Rel(abs, candidate); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return errors.New("key must be outside the working, configuration, data and backup directories")
		}
		base, err := os.Stat(abs)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for dir := parent; ; dir = filepath.Dir(dir) {
			info, err := os.Stat(dir)
			if err == nil && os.SameFile(base, info) {
				return errors.New("key directory overlaps the instance or backup tree")
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	return nil
}

// PrivateDir walks from / with pinned directory descriptors. Never follow a
// symlink, including in a component created concurrently by another process.
func PrivateDir(path string, create bool) (*os.File, error) {
	dir := filepath.Dir(path)
	if !filepath.IsAbs(dir) || dir == "/" {
		return nil, errors.New("use an absolute path in a private directory")
	}
	// Darwin exposes the system temporary tree through these two aliases.
	if runtime.GOOS == "darwin" && (strings.HasPrefix(dir, "/var/") || strings.HasPrefix(dir, "/tmp/")) {
		dir = "/private" + dir
	}
	parent, err := os.Open("/")
	if err != nil {
		return nil, err
	}
	parts := strings.Split(dir[1:], "/")
	for i, part := range parts {
		child, err := openChild(parent, part, create)
		parent.Close()
		if err != nil {
			return nil, fmt.Errorf("open private key directory %q: %w", part, err)
		}
		info, err := child.Stat()
		if err != nil {
			child.Close()
			return nil, err
		}
		uid := int(info.Sys().(*syscall.Stat_t).Uid)
		own := uid == os.Geteuid()
		sticky := uid == 0 && info.Mode()&os.ModeSticky != 0
		if (!own && uid != 0) || (info.Mode().Perm()&0022 != 0 && !sticky) || (i == len(parts)-1 && (!own || info.Mode().Perm()&0077 != 0)) {
			child.Close()
			return nil, fmt.Errorf("unsafe key directory %q: use a private 0700 directory owned by the service account under trusted parents", part)
		}
		parent = child
	}
	return parent, nil
}

func openChild(parent *os.File, name string, create bool) (*os.File, error) {
	fd := int(parent.Fd())
	const flags = unix.O_DIRECTORY | unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	next, err := unix.Openat(fd, name, flags, 0)
	if errors.Is(err, unix.ENOENT) && create {
		if err = unix.Mkdirat(fd, name, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
		if err = parent.Sync(); err != nil {
			return nil, err
		}
		next, err = unix.Openat(fd, name, flags, 0)
	}
	runtime.KeepAlive(parent)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(next), name), nil
}

// Create publishes a fresh secret with no replacement and no permissive window.
func Create(path string, key []byte) error {
	dir, err := PrivateDir(path, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	name := filepath.Base(path)
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return fmt.Errorf("create new secret without replacing any existing key: %w", err)
	}
	f := os.NewFile(uintptr(fd), name)
	_, writeErr := f.Write(key)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		_ = unix.Unlinkat(int(dir.Fd()), name, 0)
		return err
	}
	return dir.Sync()
}

// CheckReplacement checks the target mount and probes the same parent used
// for atomic rename. It cannot guarantee a later write, so the rotation
// recovery bridge is still required.
func CheckReplacement(path string) error {
	if err := checkMount(path); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".halro-rotation-check-*")
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}
