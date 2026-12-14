package main

import (
	"fmt"
	"runtime/debug"
	"strings"
	"time"
)

// buildTag, buildCommit, buildDev, buildBranch, and buildTime may be set at
// link time (-ldflags "-X main.buildTag=... -X main.buildCommit=...").
// Release builds set buildTag to the release tag and leave buildDev empty;
// local/dev builds either leave buildTag empty/"dev" or set buildDev=true.
var (
	buildTag    string
	buildCommit string
	buildDev    string
	buildBranch string
	buildTime   string
)

type vcsBuildInfo struct {
	commit string
	dirty  bool
	when   string
}

func readVCSBuildInfo() vcsBuildInfo {
	var info vcsBuildInfo
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return info
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			if len(s.Value) > 12 {
				info.commit = s.Value[:12]
			} else {
				info.commit = s.Value
			}
		case "vcs.modified":
			info.dirty = s.Value == "true"
		case "vcs.time":
			if ts, err := time.Parse(time.RFC3339, s.Value); err == nil {
				info.when = ts.UTC().Format("2006-01-02 15:04 UTC")
			}
		}
	}
	return info
}

// isDevBuild reports whether this binary is a development build (not a tagged
// CI release). Dev builds display the amber DEV bar at the top of the TUI.
func isDevBuild() bool {
	if v := strings.TrimSpace(buildDev); v != "" {
		return strings.EqualFold(v, "true") || v == "1"
	}
	tag := strings.TrimSpace(buildTag)
	return tag == "" || tag == "dev" || strings.HasPrefix(tag, "dev-")
}

// devBuildBarText returns the label shown inside the TUI's top yellow dev bar
// (matching bedside's "branch - commit - time" format), or "" for release builds.
func devBuildBarText() string {
	if !isDevBuild() {
		return ""
	}
	vcs := readVCSBuildInfo()
	branch := strings.TrimSpace(buildBranch)
	commit := strings.TrimSpace(buildCommit)
	dirty := false
	if commit == "" {
		commit = vcs.commit
		dirty = vcs.dirty
	}
	if len(commit) > 7 {
		commit = commit[:7]
	}
	if commit != "" && dirty {
		commit += "*"
	}
	when := strings.TrimSpace(buildTime)
	if when == "" {
		when = vcs.when
	}
	parts := make([]string, 0, 3)
	if branch != "" {
		parts = append(parts, branch)
	}
	if commit != "" {
		parts = append(parts, commit)
	}
	if when != "" {
		parts = append(parts, when)
	}
	if len(parts) == 0 {
		return "development build"
	}
	return strings.Join(parts, " - ")
}

func versionString() string {
	tag := strings.TrimSpace(buildTag)
	commit := strings.TrimSpace(buildCommit)
	dirty := false
	if commit == "" {
		vcs := readVCSBuildInfo()
		commit = vcs.commit
		dirty = vcs.dirty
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
