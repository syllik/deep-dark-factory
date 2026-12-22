package file

import "syscall"

// mntLocal is MNT_LOCAL of sys/mount.h, which syscall does not have.
const mntLocal = 0x1000

func networkFS(st *syscall.Statfs_t) bool {
	return st.Flags&mntLocal == 0
}
