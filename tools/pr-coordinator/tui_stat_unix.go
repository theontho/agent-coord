//go:build unix

package prcoord

import (
	"io/fs"
	"syscall"
)

func tuiFileDevIno(fi fs.FileInfo) (dev, ino uint64) {
	if fi == nil {
		return 0, 0
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		return uint64(st.Dev), uint64(st.Ino)
	}
	return 0, 0
}
