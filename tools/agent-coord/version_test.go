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
