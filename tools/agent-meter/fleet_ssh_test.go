package meter

import (
	"slices"
	"testing"
)

// A configured host that starts with "-" must reach ssh as a host, not as an
// option such as -oProxyCommand.
func TestFleetSSHHostIsNeverAnOption(t *testing.T) {
	t.Parallel()
	const host = "-oProxyCommand=touch owned"
	args := fleetSSHArgs(host, "agent-coord status")
	at := slices.Index(args, host)
	if at < 1 || args[at-1] != "--" || !slices.Equal(args[at+1:], []string{"agent-coord status"}) {
		t.Fatalf("ssh args = %q", args)
	}
}
