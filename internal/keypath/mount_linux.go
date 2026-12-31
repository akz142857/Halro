package keypath

import (
	"errors"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// A file bind mount cannot be replaced by rename even when its parent is
// writable. Compare mount IDs, since a bind can share the parent's device.
func checkMount(path string) error {
	var file, parent unix.Statx_t
	for name, stat := range map[string]*unix.Statx_t{path: &file, filepath.Dir(path): &parent} {
		if err := unix.Statx(unix.AT_FDCWD, name, 0, unix.STATX_MNT_ID, stat); err != nil {
			if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
				break
			}
			return err
		}
	}
	if file.Mask&parent.Mask&unix.STATX_MNT_ID != 0 && file.Mnt_id != parent.Mnt_id {
		return errors.New("mount the directory containing the master key")
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return err
	}
	if fs.Flags&unix.ST_RDONLY != 0 {
		return unix.EROFS
	}
	return nil
}
