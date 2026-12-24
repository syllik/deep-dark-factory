// Package file is the secrets-file adapter of spec §4.2: it implements
// ports.Secrets and ports.SecretFiles over one directory that holds one file
// per secret. A subscription token is one more file with no special case.
//
// The directory must have mode 0700, each file 0600, and both must belong to
// the effective user of the daemon (spec §8.1). Stricter modes are refused
// too. Type, mode and owner are checked on the open descriptors on every
// Read and File, and nothing is cached, so a renewed secret needs no restart.
//
// File gives a host program that reads a secret only from a file the path of
// that file. It is a check before use: it reads no content, and that program
// opens the path again later. In between only the daemon user or root can
// change the file, provided the parents are kept as described below.
//
// To replace a secret, write a new 0600 file next to it and rename it over
// the old one. Never rewrite it in place: a reader could see half a value.
//
// Parents of the directory are not checked. Every parent directory, up to the
// root directory, must be writable only by the daemon user or root; the
// operator ensures this. File depends on it: whoever else can write a parent
// could put another directory in place of the checked one, and the program
// would read a file that nobody checked. Read depends on it less: it uses only
// objects that it checked on their own descriptors for owner and mode, so
// another non-root user cannot supply content, but can make the directory
// vanish or swap in another directory that the daemon user itself owns with
// 0700 and 0600 files. A symlink in a parent component is allowed, and the
// parents of its target must meet the same condition; the last component must
// not be a symlink.
//
// A macOS ACL that grants another user access is not visible in the mode and
// is not detected. On Linux an ACL shows in the group bits and is refused.
//
// Errors hold no value, no size of a value and no absolute path.
package file
