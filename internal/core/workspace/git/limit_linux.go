package git

import (
	"syscall"
	"unsafe"
)

// limitMemory limits the private writable memory of process pid, which must
// not be 0, to maxBytes. RLIMIT_AS would also count mapped pack files.
func limitMemory(pid int, maxBytes uint64) error {
	limit := syscall.Rlimit{Cur: maxBytes, Max: maxBytes}
	_, _, errno := syscall.RawSyscall6(syscall.SYS_PRLIMIT64, uintptr(pid), syscall.RLIMIT_DATA,
		uintptr(unsafe.Pointer(&limit)), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}
