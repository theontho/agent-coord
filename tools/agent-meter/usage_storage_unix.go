//go:build unix

package meter

import (
	"os"

	"golang.org/x/sys/unix"
)

// statWalkEntry stats e relative to the open directory fd dirFD without
// following symlinks or allocating a joined path string or fs.FileInfo.
func statWalkEntry(dirFD int, e os.DirEntry) (size int64, isReg bool, ok bool) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, e.Name(), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return 0, false, false
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return 0, false, true
	}
	return int64(st.Size), true, true
}
