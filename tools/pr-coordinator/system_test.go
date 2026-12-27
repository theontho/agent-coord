package prcoord

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func writeFakeBinary(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		content = "@echo off\r\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestStablePathAndResolveStableExecutable(t *testing.T) {
	dir := t.TempDir()
	binName := prCoordBinaryName()

	versioned := filepath.Join(dir, "state", "pr-coordinator-abc123", binName)
	writeFakeBinary(t, versioned)

	other := filepath.Join(dir, "other", binName)
	writeFakeBinary(t, other)

	homeDir := filepath.Join(dir, "home")
	launcher := filepath.Join(homeDir, ".local", "bin", binName)
	if err := os.MkdirAll(filepath.Dir(launcher), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(versioned, launcher); err != nil {
		t.Skipf("symlinks unavailable on this platform: %v", err)
	}

	// stablePath prefers the absolute symlink targeting the same binary.
	if got := stablePath(versioned, []string{other, launcher}); got != launcher {
		t.Fatalf("stablePath = %q, want %q", got, launcher)
	}
	// Relative candidates and unrelated binaries are ignored.
	if got := stablePath(versioned, []string{other, filepath.Join("relative", binName)}); got != versioned {
		t.Fatalf("stablePath(relative/other) = %q, want %q", got, versioned)
	}

	// resolveStableExecutable resolves via PATH when launcher dir is on PATH.
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PATH", filepath.Dir(launcher))
	envWithPath := []string{
		"HOME=" + homeDir,
		"USERPROFILE=" + homeDir,
		"PATH=" + filepath.Dir(launcher),
	}
	if got := resolveStableExecutable(versioned, envWithPath); got != launcher {
		t.Fatalf("resolveStableExecutable(PATH) = %q, want %q", got, launcher)
	}

	// resolveStableExecutable also resolves via ~/.local/bin even when PATH is empty.
	emptyBin := filepath.Join(dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", emptyBin)
	envNoPath := []string{
		"HOME=" + homeDir,
		"USERPROFILE=" + homeDir,
		"PATH=" + emptyBin,
	}
	if got := resolveStableExecutable(versioned, envNoPath); got != launcher {
		t.Fatalf("resolveStableExecutable(~/.local/bin) = %q, want %q", got, launcher)
	}
}

func TestCLIFallsBackToLookPathWhenExecutableDeleted(t *testing.T) {
	dir := t.TempDir()
	binName := prCoordBinaryName()

	oldExe := filepath.Join(dir, "old-version", binName)
	writeFakeBinary(t, oldExe)

	pathBinDir := filepath.Join(dir, "path-bin")
	newPathExe := filepath.Join(pathBinDir, binName)
	writeFakeBinary(t, newPathExe)

	homeDir := filepath.Join(dir, "home")
	localBinExe := filepath.Join(homeDir, ".local", "bin", binName)
	writeFakeBinary(t, localBinExe)

	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("PATH", pathBinDir)

	saved := saveGlobals()
	t.Cleanup(saved.restore)

	P = &Project{Name: "demo", ConfigFile: "/tmp/cfg.toml", Data: "/tmp/data"}
	app = &App{
		Environ: []string{
			"HOME=" + homeDir,
			"USERPROFILE=" + homeDir,
			"PATH=" + pathBinDir,
		},
		Executable: oldExe,
	}

	// While oldExe exists, CLI uses it directly.
	if got := CLI("status")[0]; got != oldExe {
		t.Fatalf("CLI before delete = %q, want %q", got, oldExe)
	}

	// Delete the old versioned binary directory (simulating skill-dump pruning).
	if err := os.RemoveAll(filepath.Dir(oldExe)); err != nil {
		t.Fatal(err)
	}

	// Concurrent CLI() calls must safely fall back to PATH without data races.
	var wg sync.WaitGroup
	results := make([]string, 16)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = CLI("status")[0]
		}(i)
	}
	wg.Wait()
	for i, got := range results {
		if got != newPathExe {
			t.Fatalf("concurrent CLI[%d] after delete = %q, want %q", i, got, newPathExe)
		}
	}

	// When PATH has no pr-coord, fall back to ~/.local/bin/pr-coord.
	emptyBin := filepath.Join(dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", emptyBin)
	app = &App{
		Environ: []string{
			"HOME=" + homeDir,
			"USERPROFILE=" + homeDir,
			"PATH=" + emptyBin,
		},
		Executable: oldExe,
	}
	if got := CLI("status")[0]; got != localBinExe {
		t.Fatalf("CLI fallback to ~/.local/bin = %q, want %q", got, localBinExe)
	}

	// Bare command name (non-path) is returned unchanged.
	app = &App{
		Environ:    []string{"PATH=" + emptyBin},
		Executable: "pr-coord",
	}
	if got := CLI("status")[0]; got != "pr-coord" {
		t.Fatalf("CLI bare executable = %q, want %q", got, "pr-coord")
	}
}

func TestExecWaitDelayPositiveWhenStopGraceZero(t *testing.T) {
	if got := execWaitDelay(0); got <= 0 {
		t.Fatalf("execWaitDelay(0) = %s, want > 0", got)
	}
	if got := execWaitDelay(-time.Second); got <= 0 {
		t.Fatalf("execWaitDelay(-1s) = %s, want > 0", got)
	}
	if got := execWaitDelay(250 * time.Millisecond); got != 250*time.Millisecond {
		t.Fatalf("execWaitDelay(250ms) = %s, want 250ms", got)
	}
	if runtime.GOOS == "windows" {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()

	p, err := (ExecRunner{}).Start(ctx, &Cmd{
		Args:       []string{"sh", "-c", `trap "" TERM; echo ready; exec sleep 60`},
		Env:        []string{"PATH=" + os.Getenv("PATH"), "PR_COORD_STOP_GRACE=0"},
		Stdout:     pw,
		NewSession: true,
	})
	if err != nil {
		pw.Close()
		t.Fatal(err)
	}
	pw.Close()

	ep := p.(*execProcess)
	if ep.cmd.WaitDelay <= 0 {
		cancel()
		_, _ = p.Wait()
		t.Fatalf("cmd.WaitDelay = %s, want > 0", ep.cmd.WaitDelay)
	}

	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil || line != "ready\n" {
		cancel()
		_, _ = p.Wait()
		t.Fatalf("ready handshake failed: line=%q err=%v", line, err)
	}

	cancel()
	done := make(chan error, 1)
	go func() {
		_, waitErr := p.Wait()
		done <- waitErr
	}()
	select {
	case waitErr := <-done:
		if !errors.Is(waitErr, context.Canceled) {
			t.Fatalf("Wait() err = %v, want context.Canceled", waitErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Wait() blocked with PR_COORD_STOP_GRACE=0")
	}
}
