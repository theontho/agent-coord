package main

import (
	"strings"
	"testing"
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
	if got := versionString(); !strings.HasPrefix(got, "agent-coord v0.1.0") {
		t.Fatalf("versionString = %q", got)
	}
	lookupModuleVersion = func() string { return "(devel)" }
	if got := versionString(); !strings.HasPrefix(got, "agent-coord dev") {
		t.Fatalf("versionString = %q", got)
	}
}

func TestDevBuildVersionMetadataFallbacks(t *testing.T) {
	origTag, origCommit, origDev, origBranch, origTime := buildTag, buildCommit, buildDev, buildBranch, buildTime
	origMod := lookupModuleVersion
	origVCS := lookupVCSBuildInfo
	t.Cleanup(func() {
		buildTag, buildCommit, buildDev, buildBranch, buildTime = origTag, origCommit, origDev, origBranch, origTime
		lookupModuleVersion = origMod
		lookupVCSBuildInfo = origVCS
	})

	// Repo source fallback inside this git checkout must supply a real commit SHA,
	// never bare "development build".
	buildTag, buildCommit, buildDev, buildBranch, buildTime = "", "", "", "", ""
	if ver := versionString(); !strings.Contains(ver, "(") {
		t.Fatalf("versionString() = %q, expected commit SHA in parens", ver)
	}

	// Pseudo-version parsing populates commit SHA when VCS settings are absent.
	lookupVCSBuildInfo = func() vcsBuildInfo { return vcsBuildInfo{} }
	lookupModuleVersion = func() string { return "v0.1.2-0.20261217073656-a727fb11be93" }
	if got := versionString(); got != "agent-coord dev (a727fb11be93)" {
		t.Fatalf("pseudo-version versionString = %q", got)
	}
}
