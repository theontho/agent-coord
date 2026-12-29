package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// buildTag, buildCommit, buildDev, buildBranch, and buildTime may be set at
// link time (-ldflags "-X main.buildTag=... -X main.buildCommit=...").
// Release builds set buildTag to the release tag and leave buildDev empty;
// local/dev builds either leave buildTag empty/"dev" or set buildDev=true.
// go install of a module tag (tools/agent-coord/vX.Y.Z) leaves them empty
// and stamps the version into the build info instead.
var (
	buildTag    string
	buildCommit string
	buildDev    string
	buildBranch string
	buildTime   string
)

type vcsBuildInfo struct {
	branch string
	commit string
	dirty  bool
	when   string
}

var (
	vcsBuildOnce        sync.Once
	vcsBuildCached      vcsBuildInfo
	lookupVCSBuildInfo  = defaultLookupVCSBuildInfo
	lookupSourceGitInfo = defaultLookupSourceGitInfo
)

func defaultLookupVCSBuildInfo() vcsBuildInfo {
	vcsBuildOnce.Do(func() {
		vcsBuildCached = readVCSBuildInfoUncached()
	})
	return vcsBuildCached
}

func isDefaultLookupVCSBuildInfo() bool {
	return reflect.ValueOf(lookupVCSBuildInfo).Pointer() == reflect.ValueOf(defaultLookupVCSBuildInfo).Pointer()
}
func defaultLookupSourceGitInfo(expectedRev string) (branch, commit string, dirty bool, ok bool) {
	_, file, _, callerOK := runtime.Caller(0)
	if !callerOK || !filepath.IsAbs(file) {
		return "", "", false, false
	}
	if info, err := os.Stat(file); err != nil || info.IsDir() {
		return "", "", false, false
	}
	dir := filepath.Dir(file)
	runGit := func(args ...string) (string, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.Output()
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(out)), true
	}
	if expectedRev != "" {
		head, headOK := runGit("rev-parse", "HEAD")
		if !headOK || !strings.HasPrefix(strings.ToLower(head), strings.ToLower(expectedRev)) {
			return "", "", false, false
		}
		if b, bOK := runGit("rev-parse", "--abbrev-ref", "HEAD"); bOK && b != "" && b != "HEAD" {
			branch = b
		}
		return branch, "", false, branch != ""
	}
	sha, shaOK := runGit("rev-parse", "--short=12", "HEAD")
	if !shaOK || sha == "" {
		return "", "", false, false
	}
	commit = sha
	if b, bOK := runGit("rev-parse", "--abbrev-ref", "HEAD"); bOK && b != "" && b != "HEAD" {
		branch = b
	}
	if st, stOK := runGit("status", "--porcelain", "--untracked-files=no"); stOK && st != "" {
		dirty = true
	}
	return branch, commit, dirty, true
}

// readBuildInfoVCS extracts commit/dirty/time stamped into the binary by the
// Go toolchain without spawning git subprocesses.
func readBuildInfoVCS() vcsBuildInfo {
	var info vcsBuildInfo
	if bi, ok := debug.ReadBuildInfo(); ok {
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
				if ts, err := time.Parse(time.RFC3339Nano, s.Value); err == nil {
					info.when = ts.UTC().Format(time.RFC3339)
				}
			}
		}
		if info.commit == "" || info.when == "" {
			if c, w, ok := parsePseudoVersionInfo(bi.Main.Version); ok {
				if info.commit == "" {
					info.commit = c
				}
				if info.when == "" {
					info.when = w
				}
			}
		}
	}
	return info
}

func readVCSBuildInfoUncached() vcsBuildInfo {
	info := readBuildInfoVCS()
	if branch, commit, dirty, ok := lookupSourceGitInfo(info.commit); ok {
		if info.branch == "" && branch != "" {
			info.branch = branch
		}
		if info.commit == "" && commit != "" {
			info.commit = commit
			info.dirty = dirty
		}
	}
	return info
}

func readVCSBuildInfo() vcsBuildInfo {
	info := lookupVCSBuildInfo()
	if info.commit == "" || info.when == "" {
		if c, w, ok := parsePseudoVersionInfo(lookupModuleVersion()); ok {
			if info.commit == "" {
				info.commit = c
			}
			if info.when == "" {
				info.when = w
			}
		}
	}
	return info
}

// A pseudo-version ends in yyyymmddhhmmss-commit (go.dev/ref/mod#pseudo-versions),
// either as v0.0.0-<time>-<commit> or vX.Y.Z-0.<time>-<commit>.
var pseudoVersion = regexp.MustCompile(`(?:^|[.-])([0-9]{14})-([0-9a-fA-F]{12})$`)

func parsePseudoVersionInfo(v string) (commit, when string, ok bool) {
	m := pseudoVersion.FindStringSubmatch(strings.TrimSpace(v))
	if len(m) != 3 {
		return "", "", false
	}
	ts, err := time.Parse("20060102150405", m[1])
	if err != nil {
		return "", "", false
	}
	return strings.ToLower(m[2]), ts.UTC().Format(time.RFC3339), true
}

// lookupModuleVersion is the version Go stamped for a module install
// (v0.1.0, a pseudo-version, or "(devel)"). Tests replace it.
var lookupModuleVersion = func() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	return bi.Main.Version
}

// isModuleRelease reports whether v is a tagged module version such as v0.1.0
// or v1.2.3-rc.1. Pseudo-versions and "(devel)" are not releases.
func isModuleRelease(v string) bool {
	if !strings.HasPrefix(v, "v") || strings.ContainsAny(v, "+/") || pseudoVersion.MatchString(v) {
		return false
	}
	core, _, _ := strings.Cut(v[1:], "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.TrimLeft(p, "0123456789") != "" {
			return false
		}
	}
	return true
}

func versionString() string {
	tag := strings.TrimSpace(buildTag)
	commit := strings.TrimSpace(buildCommit)
	dirty := false
	if commit == "" {
		// versionString only needs commit+dirty (never branch): if Go stamped
		// vcs.revision into debug.ReadBuildInfo, avoid spawning git via
		// lookupSourceGitInfo.
		if isDefaultLookupVCSBuildInfo() {
			if bi := readBuildInfoVCS(); bi.commit != "" {
				commit = bi.commit
				dirty = bi.dirty
			}
		}
		if commit == "" {
			vcs := readVCSBuildInfo()
			commit = vcs.commit
			dirty = vcs.dirty
		}
	}
	if tag == "" {
		if v := lookupModuleVersion(); isModuleRelease(v) {
			tag = v
		} else {
			tag = "dev"
		}
	}
	if commit == "" {
		return "agent-coord " + tag
	}
	if dirty {
		return fmt.Sprintf("agent-coord %s (%s, dirty)", tag, commit)
	}
	return fmt.Sprintf("agent-coord %s (%s)", tag, commit)
}
