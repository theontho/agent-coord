package meter

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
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
	vcsBuildOnce       sync.Once
	vcsBuildCached     vcsBuildInfo
	lookupVCSBuildInfo = func() vcsBuildInfo {
		vcsBuildOnce.Do(func() {
			vcsBuildCached = readVCSBuildInfoUncached()
		})
		return vcsBuildCached
	}
	lookupSourceGitInfo = defaultLookupSourceGitInfo
	lookupExeModTime    = defaultLookupExeModTime
)

func defaultLookupExeModTime() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return ""
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return ""
	}
	return fi.ModTime().UTC().Format(time.RFC3339)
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
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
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

func readVCSBuildInfoUncached() vcsBuildInfo {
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

// isDevBuild reports whether this binary is a development build (not a tagged
// CI release or a go install of a module release). Dev builds display the
// amber DEV bar at the top of the TUI.
func isDevBuild() bool {
	if v := strings.TrimSpace(buildDev); v != "" {
		return strings.EqualFold(v, "true") || v == "1"
	}
	tag := strings.TrimSpace(buildTag)
	if tag == "dev" || strings.HasPrefix(tag, "dev-") {
		return true
	}
	if tag != "" {
		return false
	}
	return !isModuleRelease(lookupModuleVersion())
}

type devBuildInfo struct {
	branch  string
	commit  string
	rawTime string
	builtAt time.Time
	hasTime bool
}

var buildTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05 UTC",
	"2006-01-02 15:04 UTC",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
}

// parseBuildTime parses a build timestamp in RFC3339/RFC3339Nano or legacy
// UTC formats into a time.Time. Returns ok=false for empty or unparseable inputs.
func parseBuildTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range buildTimeLayouts {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

// formatBuildAge formats the elapsed time since builtAt as a compact human
// age ("just now", "42s ago", "15m ago", "1h35m ago", "2d4h ago").
func formatBuildAge(builtAt, now time.Time) string {
	if builtAt.IsZero() || now.IsZero() {
		return ""
	}
	d := now.Sub(builtAt)
	if d <= 0 {
		return "just now"
	}
	secs := int64(d / time.Second)
	if secs <= 0 {
		return "just now"
	}
	if secs < 60 {
		return fmt.Sprintf("%ds ago", secs)
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm ago", secs/60)
	}
	if secs < 86400 {
		h := secs / 3600
		m := (secs % 3600) / 60
		if m == 0 {
			return fmt.Sprintf("%dh ago", h)
		}
		return fmt.Sprintf("%dh%dm ago", h, m)
	}
	days := secs / 86400
	h := (secs % 86400) / 3600
	if h == 0 {
		return fmt.Sprintf("%dd ago", days)
	}
	return fmt.Sprintf("%dd%dh ago", days, h)
}

func currentDevBuildInfo() (devBuildInfo, bool) {
	if !isDevBuild() {
		return devBuildInfo{}, false
	}
	vcs := readVCSBuildInfo()
	branch := strings.TrimSpace(buildBranch)
	if branch == "" {
		branch = strings.TrimSpace(vcs.branch)
	}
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
		if dirty || vcs.when == "" {
			when = strings.TrimSpace(lookupExeModTime())
		}
		if when == "" {
			when = vcs.when
		}
	}
	info := devBuildInfo{
		branch:  branch,
		commit:  commit,
		rawTime: when,
	}
	if ts, ok := parseBuildTime(when); ok {
		info.builtAt = ts
		info.hasTime = true
	}
	return info, true
}

// devBuildBarSpec returns the raw dev-build metadata string stored on tuiModel
// so renderDevBar can convert buildTime to local time and recompute live build
// age on every frame. Returns "" for release builds.
func devBuildBarSpec() string {
	info, ok := currentDevBuildInfo()
	if !ok {
		return ""
	}
	parts := make([]string, 0, 3)
	if info.branch != "" {
		parts = append(parts, info.branch)
	}
	if info.commit != "" {
		parts = append(parts, info.commit)
	}
	if info.rawTime != "" {
		parts = append(parts, info.rawTime)
	}
	if len(parts) == 0 {
		return "development build"
	}
	return strings.Join(parts, " - ")
}

func parseDevBarSpec(spec string) (devBuildInfo, bool) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return devBuildInfo{}, false
	}
	parts := strings.Split(s, " - ")
	last := strings.TrimSpace(parts[len(parts)-1])
	ts, ok := parseBuildTime(last)
	if !ok {
		return devBuildInfo{}, false
	}
	info := devBuildInfo{
		rawTime: last,
		builtAt: ts,
		hasTime: true,
	}
	head := parts[:len(parts)-1]
	switch len(head) {
	case 0:
		// timestamp only
	case 1:
		info.commit = strings.TrimSpace(head[0])
	default:
		info.commit = strings.TrimSpace(head[len(head)-1])
		info.branch = strings.TrimSpace(strings.Join(head[:len(head)-1], " - "))
	}
	return info, true
}

func formatDevBuildBar(info devBuildInfo, now time.Time, loc *time.Location, maxWidth int) string {
	if loc == nil {
		loc = time.Local
	}

	var timeFull, timeShort, age string
	if info.hasTime {
		localTS := info.builtAt.In(loc)
		timeFull = localTS.Format("2006-01-02 15:04 MST")
		timeShort = localTS.Format("15:04")
		age = formatBuildAge(info.builtAt, now)
		if age != "" {
			timeFull = fmt.Sprintf("%s (%s)", timeFull, age)
			timeShort = fmt.Sprintf("%s (%s)", timeShort, age)
		}
	} else if info.rawTime != "" {
		timeFull = info.rawTime
	}

	parts := make([]string, 0, 3)
	if info.branch != "" {
		parts = append(parts, info.branch)
	}
	if info.commit != "" {
		parts = append(parts, info.commit)
	}
	if timeFull != "" {
		parts = append(parts, timeFull)
	}
	if len(parts) == 0 {
		if maxWidth > 0 {
			return truncateRunes("development build", maxWidth)
		}
		return "development build"
	}

	full := strings.Join(parts, " - ")
	if maxWidth <= 0 || utf8.RuneCountInString(full) <= maxWidth {
		return full
	}

	// Compact fallbacks for narrow terminals so commit/branch + local time + age
	// stay legible instead of clipping the age off the right edge.
	if info.hasTime {
		candidates := make([]string, 0, 5)
		if info.branch != "" && info.commit != "" {
			candidates = append(candidates, fmt.Sprintf("%s - %s · %s", info.branch, info.commit, timeShort))
		}
		primary := info.commit
		if primary == "" {
			primary = info.branch
		}
		if primary != "" {
			candidates = append(candidates, fmt.Sprintf("%s · %s", primary, timeShort))
		} else {
			candidates = append(candidates, timeShort)
		}
		if age != "" {
			if primary != "" {
				candidates = append(candidates, fmt.Sprintf("%s (%s)", primary, age))
			}
			candidates = append(candidates, age)
		}
		for _, c := range candidates {
			if utf8.RuneCountInString(c) <= maxWidth {
				return c
			}
		}
		if len(candidates) > 0 {
			return truncateRunes(candidates[len(candidates)-1], maxWidth)
		}
	}

	return truncateRunes(full, maxWidth)
}

func formatDevBarSpec(spec string, now time.Time, loc *time.Location, maxWidth int) string {
	if info, ok := parseDevBarSpec(spec); ok {
		return formatDevBuildBar(info, now, loc, maxWidth)
	}
	s := strings.TrimSpace(spec)
	if maxWidth > 0 {
		return truncateRunes(s, maxWidth)
	}
	return s
}

// devBuildBarTextAt returns the formatted dev-bar label for the given reference
// time, timezone, and optional max display width (0 for unbounded), or "" for
// release builds.
func devBuildBarTextAt(now time.Time, loc *time.Location, maxWidth int) string {
	info, ok := currentDevBuildInfo()
	if !ok {
		return ""
	}
	return formatDevBuildBar(info, now, loc, maxWidth)
}

// devBuildBarText returns the label shown inside the TUI's top yellow dev bar
// in local time with build age, or "" for release builds.
func devBuildBarText() string {
	return devBuildBarTextAt(time.Now(), time.Local, 0)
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
