package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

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

	buildDev = "true"
	buildBranch = "prcoord-tui"
	buildTime = "2026-12-14 07:00 UTC"
	if !isDevBuild() {
		t.Fatal("explicit buildDev=true should force dev build")
	}
	if got, want := devBuildBarText(), "prcoord-tui - 1234567 - 2026-12-14 07:00 UTC"; got != want {
		t.Fatalf("devBuildBarText() = %q, want %q", got, want)
	}

	buildDev = "false"
	buildTag = "dev"
	if isDevBuild() {
		t.Fatal("explicit buildDev=false should override dev tag")
	}
}
