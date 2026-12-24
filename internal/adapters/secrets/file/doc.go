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
// that file. It is a check before use: it reads no content, and between the
// check and the open by that program only the daemon user or root can change
// the file.
//
// To replace a secret, write a new 0600 file next to it and rename it over
// the old one. Never rewrite it in place: a reader could see half a value.
//
// Parents of the directory are not checked. Whoever can write a parent can
// only make the directory vanish or put another in its place, and every
// object used is checked on its own descriptor for owner and mode, so another
// non-root user cannot supply content. What remains is swapping in another
// directory that the daemon user itself owns with 0700 and 0600 files, which
// needs write access to the parent of that directory too. The operator keeps
// the parents owned by root or the daemon user. A symlink in a parent
// component is allowed; the last component must not be one.
//
// A macOS ACL that grants another user access is not visible in the mode and
// is not detected. On Linux an ACL shows in the group bits and is refused.
//
// Errors hold no value, no size of a value and no absolute path.
package file
