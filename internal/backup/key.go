package backup

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

func LoadKeyFile(path string) ([]byte, error) {
	// Validate the very file we read, even during a mount or key change.
	handle, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	info, err := handle.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("backup key path must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("backup key file must not be accessible by group or others")
	}
	key, err := io.ReadAll(io.LimitReader(handle, 33))
	if err != nil {
		clear(key)
		return nil, err
	}
	if len(key) != 32 {
		clear(key)
		return nil, fmt.Errorf("backup key file must contain exactly 32 bytes, got %d", len(key))
	}
	return key, nil
}
