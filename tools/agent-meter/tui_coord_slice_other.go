//go:build !linux

package meter

func pidInAgentsSlice(int) (inSlice bool, cgroup string, supported bool) {
	return false, "", false
}

func readAgentsSliceMem() (currentBytes, maxBytes int64, ok bool) {
	return 0, 0, false
}
