package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRunTmpfsFlagValidation(t *testing.T) {
	a, err := parseArgs([]string{"run", "--cores", "1", "--mem", "2G", "--tmpfs", "512M", "--label", "t", "--", "true"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Tmpfs == nil || *a.Tmpfs != 512*MiB {
		t.Fatalf("Tmpfs = %v, want %d", a.Tmpfs, 512*MiB)
	}
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"run", "--cores", "1", "--mem", "1G", "--tmpfs", "2G", "--label", "t", "--", "true"}, "exceeds --mem"},
		{[]string{"run", "--cores", "1", "--mem", "1G", "--tmpfs", "512M", "--shared-tmp", "--label", "t", "--", "true"}, "cannot be used with --shared-tmp"},
		{[]string{"run", "--cores", "1", "--mem", "1G", "--tmpfs", "0", "--label", "t", "--", "true"}, "greater than 0"},
	} {
		a, err := parseArgs(tc.argv)
		if err == nil {
			err = validate(a)
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("parseArgs+validate(%v) = %v, want %q", tc.argv, err, tc.want)
		}
	}
}

func TestWrapTmpfsLinuxCachesProbeAndWrapsCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_COORD_STATE_DIR", dir)
	fakeBwrap := filepath.Join(dir, "bwrap")
	if err := os.WriteFile(fakeBwrap, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	privateDir := filepath.Join(dir, "lease-tmp")
	if err := os.Mkdir(privateDir, 0o700); err != nil {
		t.Fatal(err)
	}

	origOS := goos
	origLook := tmpfsLookPath
	origBoot := tmpfsBootID
	origRun := tmpfsRunProbe
	t.Cleanup(func() {
		goos = origOS
		tmpfsLookPath = origLook
		tmpfsBootID = origBoot
		tmpfsRunProbe = origRun
	})

	goos = "linux"
	tmpfsLookPath = func(string) (string, error) { return fakeBwrap, nil }
	tmpfsBootID = func() string { return "boot-1" }
	probes := 0
	tmpfsRunProbe = func(path string, uid, gid int, probeDir string) error {
		probes++
		if path != fakeBwrap {
			t.Errorf("probe path = %q", path)
		}
		return nil
	}

	env := []string{"PATH=/bin", "TMPDIR=" + privateDir}
	cmd, newEnv, warn := wrapTmpfs([]string{"echo", "hi"}, env, privateDir, 64*MiB)
	if warn != "" {
		t.Fatalf("unexpected warn: %s", warn)
	}
	if probes != 1 {
		t.Fatalf("probes = %d, want 1", probes)
	}
	mountDir := filepath.Join(privateDir, "tmp")
	wantCmd := []string{
		fakeBwrap, "--unshare-user",
		"--uid", strconv.Itoa(os.Getuid()),
		"--gid", strconv.Itoa(os.Getgid()),
		"--dev-bind", "/", "/",
		"--size", strconv.FormatInt(64*MiB, 10),
		"--tmpfs", mountDir,
		"--", "echo", "hi",
	}
	if !reflect.DeepEqual(cmd, wantCmd) {
		t.Fatalf("cmd = %v\nwant  %v", cmd, wantCmd)
	}
	for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
		if got := getEnv(newEnv, k); got != mountDir {
			t.Errorf("%s = %q, want %q", k, got, mountDir)
		}
	}

	// Second call hits the per-host probe cache without running bwrap again.
	_, _, warn = wrapTmpfs([]string{"true"}, env, privateDir, 32*MiB)
	if warn != "" || probes != 1 {
		t.Fatalf("cache miss: warn=%q probes=%d", warn, probes)
	}

	// Changing bwrap mtime invalidates the cache and re-probes.
	future := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(fakeBwrap, future, future); err != nil {
		t.Fatal(err)
	}
	tmpfsRunProbe = func(string, int, int, string) error {
		probes++
		return errors.New("bwrap: setting up uid map: Permission denied")
	}
	cmd, newEnv, warn = wrapTmpfs([]string{"echo", "fallback"}, env, privateDir, 32*MiB)
	if probes != 2 {
		t.Fatalf("expected re-probe on mtime change, probes=%d", probes)
	}
	if !strings.Contains(warn, "Permission denied") || !reflect.DeepEqual(cmd, []string{"echo", "fallback"}) {
		t.Fatalf("fallback failed: warn=%q cmd=%v", warn, cmd)
	}
	if got := getEnv(newEnv, "TMPDIR"); got != privateDir {
		t.Fatalf("fallback changed TMPDIR to %q", got)
	}
}

func TestWrapTmpfsNonLinuxWarnsAndFallsBack(t *testing.T) {
	origOS := goos
	t.Cleanup(func() { goos = origOS })
	goos = "darwin"
	env := []string{"TMPDIR=/tmp/p"}
	cmd, newEnv, warn := wrapTmpfs([]string{"true"}, env, "/tmp/p", 16*MiB)
	if !strings.Contains(warn, "Linux-only") || !reflect.DeepEqual(cmd, []string{"true"}) || getEnv(newEnv, "TMPDIR") != "/tmp/p" {
		t.Fatalf("got cmd=%v env=%v warn=%q", cmd, newEnv, warn)
	}
}
