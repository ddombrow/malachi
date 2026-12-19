package coding

import "golang.org/x/sys/unix"

// cloneTree clones the directory src to dst, which must not exist, as an
// APFS copy-on-write clone: no data is copied until a side changes.
func cloneTree(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }

// cloneFile clones the file src to dst, which must not exist.
func cloneFile(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }
