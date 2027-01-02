package app

import "golang.org/x/sys/unix"

func publishLocalDirectory(stage, live string, existing bool) error {
	flag := unix.RENAME_EXCL
	if existing {
		flag = unix.RENAME_SWAP
	}
	return unix.RenamexNp(stage, live, uint32(flag))
}
