//go:build !unix

package prcoord

import "io/fs"

func tuiFileDevIno(fi fs.FileInfo) (dev, ino uint64) {
	return 0, 0
}
