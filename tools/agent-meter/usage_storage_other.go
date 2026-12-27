//go:build !unix

package meter

import "os"

func statWalkEntry(_ int, e os.DirEntry) (size int64, isReg bool, ok bool) {
	info, err := e.Info()
	if err != nil {
		return 0, false, false
	}
	if !info.Mode().IsRegular() {
		return 0, false, true
	}
	return info.Size(), true, true
}
