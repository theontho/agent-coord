package main

import (
	"strings"
	"testing"
	"time"
)

func TestModuleReleaseVersion(t *testing.T) {
	if !isModuleRelease("v0.1.0") || !isModuleRelease("v1.2.3") || !isModuleRelease("v1.2.3-rc.1") {
		t.Fatal("tagged module versions should be releases")
	}
	for _, v := range []string{"", "(devel)", "dev", "v0.0.0-20261217010101-abcdefabcdef", "v1.2.4-0.20261217010101-abcdefabcdef", "agent-coord-abc"} {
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
	if got := versionString(); !strings.HasPrefix(got, "agent-coord v0.1.0") {
		t.Fatalf("versionString = %q", got)
	}
	lookupModuleVersion = func() string { return "(devel)" }
	if !isDevBuild() {
		t.Fatal("a local build should stay a dev build")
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
	if got := versionString(); got != "agent-coord dev (a727fb11be93)" {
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
