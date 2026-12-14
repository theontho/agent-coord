package main

import (
	"fmt"
	"runtime/debug"
	"strings"
)

// buildTag and buildCommit are set at link time by .github/workflows/release.yml
// (-ldflags "-X main.buildTag=... -X main.buildCommit=...").
var (
	buildTag    string
	buildCommit string
)

func versionString() string {
	tag := strings.TrimSpace(buildTag)
	commit := strings.TrimSpace(buildCommit)
	dirty := false
	if commit == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				switch s.Key {
				case "vcs.revision":
					if len(s.Value) > 12 {
						commit = s.Value[:12]
					} else {
						commit = s.Value
					}
				case "vcs.modified":
					dirty = s.Value == "true"
				}
			}
		}
	}
	if tag == "" {
		tag = "dev"
	}
	if commit == "" {
		return "agent-coord " + tag
	}
	if dirty {
		return fmt.Sprintf("agent-coord %s (%s, dirty)", tag, commit)
	}
	return fmt.Sprintf("agent-coord %s (%s)", tag, commit)
}
