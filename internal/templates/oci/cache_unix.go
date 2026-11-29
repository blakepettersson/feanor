//go:build unix

package oci

import (
	"fmt"
	"os"
	"syscall"
)

// private refuses a cache directory open to other users or owned by
// another user.
func private(dir string, fi os.FileInfo) error {
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s is open to other users (mode %o); want 0700", dir, perm)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: can't tell who owns it", dir)
	}
	if uid := os.Getuid(); int(st.Uid) != uid {
		return fmt.Errorf("%s is owned by user %d, not this process's (%d)", dir, st.Uid, uid)
	}
	return nil
}
