package prcoord

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestModuleReleaseVersion(t *testing.T) {
	if !isModuleRelease("v0.1.0") || !isModuleRelease("v1.2.3") || !isModuleRelease("v1.2.3-rc.1") {
		t.Fatal("tagged module versions should be releases")
	}
	for _, v := range []string{"", "(devel)", "dev", "v0.0.0-20261217010101-abcdefabcdef", "v1.2.4-0.20261217010101-abcdefabcdef", "pr-coordinator-abc"} {
		if isModuleRelease(v) {
			t.Fatalf("%q should not be a module release", v)
		}
	}

	origTag, origCommit, origDev := buildTag, buildCommit, buildDev
	origLookup := lookupModuleVersion
	t.Cleanup(func() {
		buildTag, buildCommit, buildDev = origTag, origCommit, origDev
		lookupModuleVersion = origLookup
	})
	buildTag, buildCommit, buildDev = "", "", ""
	lookupModuleVersion = func() string { return "v0.1.0" }
	if isDevBuild() {
		t.Fatal("go install of v0.1.0 should not be a dev build")
	}
	if got := versionString(); !strings.HasPrefix(got, "pr-coord v0.1.0") {
		t.Fatalf("versionString = %q", got)
	}
	lookupModuleVersion = func() string { return "v0.0.0-20261217010101-abcdefabcdef" }
	if !isDevBuild() {
		t.Fatal("a pseudo-version should be a dev build")
	}
	if got := versionString(); !strings.HasPrefix(got, "pr-coord dev") {
		t.Fatalf("versionString = %q", got)
	}
}

func TestVersionFlag(t *testing.T) {
	for _, argv := range [][]string{{"--version"}, {"version"}} {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), argv, nil, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("%v exit code %d stderr=%q", argv, code, stderr.String())
		}
		if !strings.HasPrefix(strings.TrimSpace(stdout.String()), "pr-coord ") {
			t.Fatalf("%v unexpected stdout %q", argv, stdout.String())
		}
	}
}

func TestVersionDevBuildMetadata(t *testing.T) {
	origTag, origCommit, origDev, origBranch, origTime := buildTag, buildCommit, buildDev, buildBranch, buildTime
	defer func() {
		buildTag, buildCommit, buildDev, buildBranch, buildTime = origTag, origCommit, origDev, origBranch, origTime
	}()

	buildTag, buildCommit, buildDev, buildBranch, buildTime = "", "", "", "", ""
	if !isDevBuild() {
		t.Fatal("empty buildTag should be a dev build")
	}
	if got := devBuildBarText(); got == "" {
		t.Fatal("dev build should return non-empty dev bar text")
	}

	buildTag = "pr-coordinator-abc1234"
	buildCommit = "1234567890abcdef"
	buildDev = ""
	if isDevBuild() {
		t.Fatal("tagged release should not be a dev build")
	}
	if got := devBuildBarText(); got != "" {
		t.Fatalf("release build should have empty dev bar text, got %q", got)
	}
	if got := versionString(); got != "pr-coord pr-coordinator-abc1234 (1234567890abcdef)" {
		t.Fatalf("unexpected versionString: %q", got)
	}

	pst := time.FixedZone("PST", -8*3600)
	now := time.Date(2026, 12, 15, 7, 30, 7, 0, time.UTC)

	buildDev = "true"
	buildBranch = "prcoord-tui"
	buildTime = "2026-12-15T05:55:07Z"
	if !isDevBuild() {
		t.Fatal("explicit buildDev=true should force dev build")
	}
	if got, want := devBuildBarTextAt(now, pst, 0), "prcoord-tui - 1234567 - 2026-12-14 21:55 PST (1h35m ago)"; got != want {
		t.Fatalf("devBuildBarTextAt(RFC3339) = %q, want %q", got, want)
	}

	buildTime = "2026-12-15 05:55 UTC"
	if got, want := devBuildBarTextAt(now, pst, 0), "prcoord-tui - 1234567 - 2026-12-14 21:55 PST (1h35m ago)"; got != want {
		t.Fatalf("devBuildBarTextAt(legacy UTC) = %q, want %q", got, want)
	}

	buildTime = "not-a-timestamp"
	if got, want := devBuildBarTextAt(now, pst, 0), "prcoord-tui - 1234567 - not-a-timestamp"; got != want {
		t.Fatalf("devBuildBarTextAt(unparseable) = %q, want %q", got, want)
	}

	buildTime = ""
	if got := devBuildBarTextAt(now, pst, 0); !strings.HasPrefix(got, "prcoord-tui - 1234567") || strings.Contains(got, "0001-01-01") {
		t.Fatalf("devBuildBarTextAt(empty) = %q, unexpected output", got)
	}

	buildDev = "false"
	buildTag = "dev"
	if isDevBuild() {
		t.Fatal("explicit buildDev=false should override dev tag")
	}
}

func TestDevBannerParseAndAgeFormatting(t *testing.T) {
	pst := time.FixedZone("PST", -8*3600)
	wantUTC := time.Date(2026, 12, 15, 5, 55, 7, 0, time.UTC)
	wantMinUTC := time.Date(2026, 12, 15, 5, 55, 0, 0, time.UTC)

	parseCases := []struct {
		raw  string
		ok   bool
		want time.Time
	}{
		{"2026-12-15T05:55:07Z", true, wantUTC},
		{"2026-12-15T05:55:07.123456Z", true, wantUTC.Add(123456 * time.Microsecond)},
		{"2026-12-15T07:55:07+02:00", true, wantUTC},
		{"2026-12-15 05:55:07 UTC", true, wantUTC},
		{"2026-12-15 05:55 UTC", true, wantMinUTC},
		{"2026-12-15 05:55:07", true, wantUTC},
		{"2026-12-15 05:55", true, wantMinUTC},
		{"", false, time.Time{}},
		{"   ", false, time.Time{}},
		{"not-a-date", false, time.Time{}},
	}
	for _, tc := range parseCases {
		got, ok := parseBuildTime(tc.raw)
		if ok != tc.ok {
			t.Fatalf("parseBuildTime(%q) ok=%v, want %v", tc.raw, ok, tc.ok)
		}
		if ok && !got.Equal(tc.want) {
			t.Fatalf("parseBuildTime(%q) = %v, want %v", tc.raw, got, tc.want)
		}
		if ok {
			if local := got.In(pst).Format("2006-01-02 15:04 MST"); local != "2026-12-14 21:55 PST" {
				t.Fatalf("parseBuildTime(%q).In(PST) = %q, want %q", tc.raw, local, "2026-12-14 21:55 PST")
			}
		}
	}

	built := time.Date(2026, 12, 15, 5, 55, 7, 0, time.UTC)
	ageCases := []struct {
		delta time.Duration
		want  string
	}{
		{-5 * time.Minute, "just now"},
		{-3 * time.Second, "just now"},
		{0, "just now"},
		{500 * time.Millisecond, "just now"},
		{1 * time.Second, "1s ago"},
		{42 * time.Second, "42s ago"},
		{59 * time.Second, "59s ago"},
		{60 * time.Second, "1m ago"},
		{15*time.Minute + 40*time.Second, "15m ago"},
		{59*time.Minute + 59*time.Second, "59m ago"},
		{time.Hour, "1h ago"},
		{time.Hour + 35*time.Minute, "1h35m ago"},
		{23*time.Hour + 59*time.Minute, "23h59m ago"},
		{24 * time.Hour, "1d ago"},
		{26*time.Hour + 15*time.Minute, "1d2h ago"},
		{48 * time.Hour, "2d ago"},
		{51*time.Hour + 30*time.Minute, "2d3h ago"},
	}
	for _, tc := range ageCases {
		if got := formatBuildAge(built, built.Add(tc.delta)); got != tc.want {
			t.Fatalf("formatBuildAge(delta=%v) = %q, want %q", tc.delta, got, tc.want)
		}
	}

	// Empty and unparseable devBuildInfo degrade cleanly.
	if got := formatDevBuildBar(devBuildInfo{branch: "main", commit: "fb6b09a"}, built.Add(time.Hour), pst, 0); got != "main - fb6b09a" {
		t.Fatalf("empty buildTime format = %q, want %q", got, "main - fb6b09a")
	}
	if got := formatDevBuildBar(devBuildInfo{branch: "main", commit: "fb6b09a", rawTime: "bad-time"}, built.Add(time.Hour), pst, 0); got != "main - fb6b09a - bad-time" {
		t.Fatalf("unparseable buildTime format = %q, want %q", got, "main - fb6b09a - bad-time")
	}
}

func TestDevBuildVersionMetadataFallbacks(t *testing.T) {
	origTag, origCommit, origDev, origBranch, origTime := buildTag, buildCommit, buildDev, buildBranch, buildTime
	origMod := lookupModuleVersion
	origVCS := lookupVCSBuildInfo
	origExe := lookupExeModTime
	t.Cleanup(func() {
		buildTag, buildCommit, buildDev, buildBranch, buildTime = origTag, origCommit, origDev, origBranch, origTime
		lookupModuleVersion = origMod
		lookupVCSBuildInfo = origVCS
		lookupExeModTime = origExe
	})

	// Repo source fallback inside this git checkout must supply a real commit SHA,
	// never bare "development build".
	buildTag, buildCommit, buildDev, buildBranch, buildTime = "", "", "", "", ""
	spec := devBuildBarSpec()
	if spec == "" || spec == "development build" {
		t.Fatalf("devBuildBarSpec() = %q, expected git SHA/metadata", spec)
	}
	if ver := versionString(); !strings.Contains(ver, "(") {
		t.Fatalf("versionString() = %q, expected commit SHA in parens", ver)
	}

	// Pseudo-version parsing populates commit SHA and timestamp in both
	// devBuildBarTextAt and versionString when VCS settings are absent.
	lookupVCSBuildInfo = func() vcsBuildInfo { return vcsBuildInfo{} }
	lookupModuleVersion = func() string { return "v0.1.2-0.20261217073656-a727fb11be93" }
	lookupExeModTime = func() string { return "" }
	pst := time.FixedZone("PST", -8*3600)
	now := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	if got := versionString(); got != "pr-coord dev (a727fb11be93)" {
		t.Fatalf("pseudo-version versionString = %q", got)
	}
	if got, want := devBuildBarTextAt(now, pst, 0), "a727fb1 - 2026-12-16 23:36 PST (1h23m ago)"; got != want {
		t.Fatalf("pseudo-version devBuildBarTextAt = %q, want %q", got, want)
	}

	// Dirty build or empty vcs.when prefers lookupExeModTime over commit time.
	lookupModuleVersion = func() string { return "(devel)" }
	lookupVCSBuildInfo = func() vcsBuildInfo {
		return vcsBuildInfo{branch: "feat/openrouter", commit: "1234567890ab", dirty: true, when: "2026-12-10T00:00:00Z"}
	}
	lookupExeModTime = func() string { return "2026-12-17T08:30:00Z" }
	if got, want := devBuildBarTextAt(now, pst, 0), "feat/openrouter - 1234567* - 2026-12-17 00:30 PST (30m ago)"; got != want {
		t.Fatalf("dirty devBuildBarTextAt = %q, want %q", got, want)
	}

	lookupVCSBuildInfo = func() vcsBuildInfo {
		return vcsBuildInfo{branch: "main", commit: "1234567890ab", dirty: false, when: ""}
	}
	if got, want := devBuildBarTextAt(now, pst, 0), "main - 1234567 - 2026-12-17 00:30 PST (30m ago)"; got != want {
		t.Fatalf("empty-vcs.when devBuildBarTextAt = %q, want %q", got, want)
	}
}
