//go:build windows

package meter

// ensurePrivateSSHControlDir is unused on Windows where OpenSSH ControlMaster
// Unix sockets are unavailable.
func ensurePrivateSSHControlDir(string) bool {
	return false
}
