package app

import "golang.org/x/sys/unix"

func publishLocalDirectory(stage, live string, existing bool) error {
	flag := unix.RENAME_NOREPLACE
	if existing {
		flag = unix.RENAME_EXCHANGE
	}
	return unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, live, uint(flag))
}
