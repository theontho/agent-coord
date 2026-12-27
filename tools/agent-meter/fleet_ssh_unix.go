//go:build !windows

package meter

import (
	"os"
	"syscall"
)

// ensurePrivateSSHControlDir creates dir with 0700 permissions and verifies
// (without following symlinks) that it is a real directory owned by the
// current UID and inaccessible to group/other users.
func ensurePrivateSSHControlDir(dir string) bool {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return false
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return false
		}
		info, err = os.Lstat(dir)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
			return false
		}
	}
	return true
}
