// Package file is the instance lock of the daemon: ports.Lock as an flock on
// the data directory itself.
//
// There is no lock file. Nothing is created or written, nothing is left over
// after a crash, and nobody can delete a lock file and so let a second daemon
// in.
//
// The kernel holds the lock for an open file description:
//   - a killed holder frees the lock, because the kernel closes its
//     descriptors;
//   - a child process does not keep the lock, because the descriptor is
//     opened with O_CLOEXEC;
//   - a second TryAcquire in the same process, through the same or another
//     Lock, gets ports.ErrLocked, because each call opens its own file
//     description.
//
// The data directory must belong to the effective user with mode 0700
// exactly: any user who can open it for reading could take the lock and keep
// the daemon out. Its last path component must not be a symlink. Ancestors of
// the data directory are not checked. Moving or replacing the data directory
// under a running daemon is outside the guarantee.
//
// Network file systems are refused, because flock can be local to one machine
// there and two hosts could both hold the lock. On darwin that is every mount
// not marked local. On linux it is a list of known types, which cannot be
// complete.
package file
