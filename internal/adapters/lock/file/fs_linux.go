package file

import "syscall"

// File system magic numbers, as in statfs(2) and linux/magic.h.
const (
	magicNFS  = 0x6969
	magicSMB  = 0x517b
	magicCIFS = 0xff534d42
	magicSMB2 = 0xfe534d42
	magic9P   = 0x01021997
	magicAFS  = 0x5346414f
	magicKAFS = 0x6b414653
	magicCeph = 0x00c36400
	magicFUSE = 0x65735546 // also sshfs and virtiofs
)

func networkFS(st *syscall.Statfs_t) bool {
	switch uint32(st.Type) {
	case magicNFS, magicSMB, magicCIFS, magicSMB2, magic9P, magicAFS, magicKAFS, magicCeph, magicFUSE:
		return true
	}
	return false
}
