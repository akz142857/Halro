package vault

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/akz142857/Halro/internal/keypath"
	"golang.org/x/sys/unix"
)

func openManaged(dir *os.File, path string) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(path), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	st := info.Sys().(*syscall.Stat_t)
	if int(st.Uid) != os.Geteuid() || st.Nlink != 1 || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != MasterKeySize {
		f.Close()
		return nil, errors.New("managed key must be a private 32-byte regular file with a single link owned by the service account")
	}
	return f, nil
}

func replaceManaged(path string, key []byte) error {
	dir, err := keypath.PrivateDir(path, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	current, err := openManaged(dir, path)
	if err != nil {
		return err
	}
	defer current.Close()
	var suffix [16]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	name := ".halro-master-key-" + hex.EncodeToString(suffix[:])
	d := int(dir.Fd())
	fd, err := unix.Openat(d, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	defer unix.Unlinkat(d, name, 0)
	_, writeErr := f.Write(key)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := unix.Renameat(d, name, d, filepath.Base(path)); err != nil {
		return err
	}
	return dir.Sync()
}
