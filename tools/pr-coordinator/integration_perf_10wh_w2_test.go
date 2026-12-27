//go:build integration

package prcoord

// Real-Git integration tests and benchmarks for batched trainRefresh operations.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func runRealGitInput(tb testing.TB, dir, input string, args ...string) string {
	tb.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Bench",
		"GIT_AUTHOR_EMAIL=bench@example.com",
		"GIT_COMMITTER_NAME=Bench",
		"GIT_COMMITTER_EMAIL=bench@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func realTrainSh(ctx context.Context, argv []string, dir string, timeout time.Duration) (int, string, error) {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=Bench",
		"GIT_AUTHOR_EMAIL=bench@example.com",
		"GIT_COMMITTER_NAME=Bench",
		"GIT_COMMITTER_EMAIL=bench@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), string(out), nil
		}
		return 1, string(out), err
	}
	return 0, string(out), nil
}

func setupBenchGitRefreshRepo(tb testing.TB, mode string) (remoteDir, wtDir, featureSHA string) {
	tb.Helper()
	root := tb.TempDir()
	remoteDir = filepath.Join(root, "remote.git")
	wtDir = filepath.Join(root, "wt")
	if err := os.MkdirAll(remoteDir, 0o755); err != nil {
		tb.Fatal(err)
	}
	runRealGit(tb, remoteDir, "init", "--bare", "-q", "-b", "trunk")

	var fi strings.Builder
	commit := func(branch, msg string, from string, ops func()) {
		fi.WriteString("commit refs/heads/" + branch + "\n")
		fi.WriteString("committer Bench <bench@example.com> 1700000000 +0000\n")
		fmt.Fprintf(&fi, "data %d\n%s\n", len(msg), msg)
		if from != "" {
			fi.WriteString("from " + from + "\n")
		}
		ops()
		fi.WriteString("\n")
	}
	writeInline := func(path, content string) {
		fmt.Fprintf(&fi, "M 100644 inline %s\ndata %d\n%s\n", path, len(content), content)
	}

	switch mode {
	case "conflicts80":
		// Base commit with 80 generated files.
		fi.WriteString("commit refs/heads/trunk\nmark :1\ncommitter Bench <bench@example.com> 1700000000 +0000\ndata 4\ninit\n")
		for i := range 80 {
			writeInline(fmt.Sprintf("gen/f%03d.txt", i), fmt.Sprintf("v0-%d\n", i))
		}
		fi.WriteString("\n")
		// Trunk modifies 60 and deletes 20.
		commit("trunk", "trunk updates", ":1", func() {
			for i := range 60 {
				writeInline(fmt.Sprintf("gen/f%03d.txt", i), fmt.Sprintf("trunk-%d\n", i))
			}
			for i := 60; i < 80; i++ {
				fmt.Fprintf(&fi, "D gen/f%03d.txt\n", i)
			}
		})
		// Feature modifies all 80 -> 60 content conflicts + 20 modify/delete conflicts.
		commit("feature", "feature updates", ":1", func() {
			for i := range 80 {
				writeInline(fmt.Sprintf("gen/f%03d.txt", i), fmt.Sprintf("feature-%d\n", i))
			}
		})
	case "stale50_2000":
		fi.WriteString("commit refs/heads/trunk\nmark :1\ncommitter Bench <bench@example.com> 1700000000 +0000\ndata 4\ninit\n")
		writeInline("src/app.txt", "base\n")
		fi.WriteString("\n")
		commit("trunk", "add old gen", ":1", func() {
			for i := range 10 {
				writeInline(fmt.Sprintf("gen/old-%02d.txt", i), fmt.Sprintf("old-%d\n", i))
			}
		})
		commit("trunk", "drop old gen", "", func() {
			for i := range 10 {
				fmt.Fprintf(&fi, "D gen/old-%02d.txt\n", i)
			}
		})
		for c := range 2000 {
			msg := fmt.Sprintf("c%d", c)
			fi.WriteString("commit refs/heads/trunk\n")
			fi.WriteString("committer Bench <bench@example.com> 1700000000 +0000\n")
			fmt.Fprintf(&fi, "data %d\n%s\n", len(msg), msg)
			writeInline("src/app.txt", fmt.Sprintf("v%d\n", c))
			fi.WriteString("\n")
		}
		commit("feature", "feature gen files", ":1", func() {
			for i := range 10 {
				writeInline(fmt.Sprintf("gen/old-%02d.txt", i), fmt.Sprintf("old-%d\n", i))
			}
			for i := range 40 {
				writeInline(fmt.Sprintf("gen/new-%02d.txt", i), fmt.Sprintf("new-%d\n", i))
			}
		})
	default:
		tb.Fatalf("unknown mode %s", mode)
	}

	runRealGitInput(tb, remoteDir, fi.String(), "fast-import", "--quiet")
	runRealGit(tb, root, "clone", "-q", "-b", "feature", remoteDir, wtDir)
	featureSHA = runRealGit(tb, wtDir, "rev-parse", "HEAD")
	return remoteDir, wtDir, featureSHA
}

func benchTrainRefreshMode(b *testing.B, mode string) {
	remoteDir, wtDir, featureSHA := setupBenchGitRefreshRepo(b, mode)
	benchInProcessProject(b, "")
	P.generatedFull = regexp.MustCompile(`^gen/`)
	P.Cfg.Landing.QuickGate = nil
	P.Cfg.Landing.QuickTests = nil
	P.Checkout = wtDir
	Patch(b, &trainSh, realTrainSh)
	Patch(b, &trainStatus, func(context.Context, int, string, string) error { return nil })
	Patch(b, &trainNeedAgent, func(_ context.Context, _ int, why string) error {
		return fmt.Errorf("unexpected need-agent: %s", why)
	})
	Patch(b, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
		return &Proc{Stdout: landingPullResponse(b, landingOpenPR(featureSHA))}, nil
	})

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		runRealGit(b, remoteDir, "update-ref", "refs/heads/feature", featureSHA)
		runRealGit(b, wtDir, "reset", "--hard", "-q", featureSHA)
		runRealGit(b, wtDir, "clean", "-fdx", "-q")
		b.StartTimer()

		res, err := trainRefresh(context.Background(), 7, wtDir, "feature", trainAlways, "")
		if err != nil || res != refreshPushed {
			b.Fatalf("mode=%s: res=%v err=%v", mode, res, err)
		}
	}
	b.StopTimer()
	if mode == "stale50_2000" {
		if Exists(filepath.Join(wtDir, "gen", "old-00.txt")) {
			b.Fatal("stale generated file was not dropped")
		}
		if !Exists(filepath.Join(wtDir, "gen", "new-00.txt")) {
			b.Fatal("new generated file was wrongly dropped")
		}
	}
	if mode == "conflicts80" {
		if Exists(filepath.Join(wtDir, "gen", "f079.txt")) {
			b.Fatal("deleted generated file was resurrected")
		}
		raw, err := os.ReadFile(filepath.Join(wtDir, "gen", "f000.txt"))
		if err != nil || strings.TrimSpace(string(raw)) != "trunk-0" {
			b.Fatalf("conflicted file f000.txt = %q, err=%v", string(raw), err)
		}
	}
}

func Benchmark10WHW2_TrainRefresh_Conflicts80(b *testing.B) {
	benchTrainRefreshMode(b, "conflicts80")
}

func Benchmark10WHW2_TrainRefresh_Stale50_2000Commits(b *testing.B) {
	benchTrainRefreshMode(b, "stale50_2000")
}

func Test10WHW2_TrainRefreshSpecialCharsAndRenameDeletion(t *testing.T) {
	root := t.TempDir()
	remoteDir := filepath.Join(root, "remote.git")
	wtDir := filepath.Join(root, "wt")
	if err := os.MkdirAll(remoteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runRealGit(t, remoteDir, "init", "--bare", "-q", "-b", "trunk")
	runRealGit(t, root, "clone", "-q", remoteDir, wtDir)
	runRealGit(t, wtDir, "checkout", "-q", "-b", "trunk")

	writeFile := func(rel, content string) {
		p := filepath.Join(wtDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Base commit: special-char generated files.
	writeFile("gen/report [2026] v1.txt", "base-1\n")
	writeFile("gen/café plan.txt", "base-cafe\n")
	writeFile("gen/deleted [old].txt", "base-del\n")
	writeFile("src/code.txt", "code\n")
	runRealGit(t, wtDir, "add", "-A")
	runRealGit(t, wtDir, "commit", "-q", "-m", "init")
	baseSHA := runRealGit(t, wtDir, "rev-parse", "HEAD")

	// Trunk: modify report [2026] v1, delete deleted [old], add+delete stale-del, add+rename renamed-old.
	writeFile("gen/report [2026] v1.txt", "trunk-1\n")
	runRealGit(t, wtDir, "rm", "-q", "--", "gen/deleted [old].txt")
	writeFile("gen/stale [del].txt", "temp\n")
	writeFile("gen/renamed old.txt", "rename-body\n")
	runRealGit(t, wtDir, "add", "-A")
	runRealGit(t, wtDir, "commit", "-q", "-m", "trunk step 1")

	runRealGit(t, wtDir, "rm", "-q", "--", "gen/stale [del].txt")
	runRealGit(t, wtDir, "mv", "gen/renamed old.txt", "gen/renamed new.txt")
	runRealGit(t, wtDir, "commit", "-q", "-m", "trunk drop and rename")
	runRealGit(t, wtDir, "push", "-q", "-u", "origin", "trunk")

	// Feature branch from baseSHA:
	// - modifies report [2026] v1.txt (conflict -> must take trunk's side)
	// - modifies deleted [old].txt (modify/delete conflict -> must be deleted, not resurrected)
	// - carries stale [del].txt and renamed old.txt (no conflict, but deleted/renamed on trunk -> must be dropped)
	// - creates brand new [2026].txt (must be preserved!)
	runRealGit(t, wtDir, "checkout", "-q", "-b", "feature", baseSHA)
	writeFile("gen/report [2026] v1.txt", "feature-1\n")
	writeFile("gen/deleted [old].txt", "feature-del\n")
	writeFile("gen/stale [del].txt", "feature-stale\n")
	writeFile("gen/renamed old.txt", "rename-body\n")
	writeFile("gen/brand new [2026].txt", "brand-new\n")
	runRealGit(t, wtDir, "add", "-A")
	runRealGit(t, wtDir, "commit", "-q", "-m", "feature changes")
	runRealGit(t, wtDir, "push", "-q", "-u", "origin", "feature")
	featureSHA := runRealGit(t, wtDir, "rev-parse", "HEAD")

	benchInProcessProject(t, "")
	P.generatedFull = regexp.MustCompile(`^gen/`)
	P.Cfg.Landing.QuickGate = nil
	P.Cfg.Landing.QuickTests = nil
	P.Checkout = wtDir
	Patch(t, &trainSh, realTrainSh)
	Patch(t, &trainStatus, func(context.Context, int, string, string) error { return nil })
	Patch(t, &trainNeedAgent, func(_ context.Context, _ int, why string) error {
		return fmt.Errorf("unexpected need-agent: %s", why)
	})
	Patch(t, &landingGh, func(_ context.Context, _ time.Duration, args ...string) (*Proc, error) {
		return &Proc{Stdout: landingPullResponse(t, landingOpenPR(featureSHA))}, nil
	})

	res, err := trainRefresh(context.Background(), 7, wtDir, "feature", trainAlways, "")
	if err != nil || res != refreshPushed {
		t.Fatalf("trainRefresh: res=%v err=%v", res, err)
	}
	// Verify every generated file's exact outcome.
	gotReport, err := os.ReadFile(filepath.Join(wtDir, "gen", "report [2026] v1.txt"))
	if err != nil || strings.TrimSpace(string(gotReport)) != "trunk-1" {
		t.Fatalf("report [2026] v1.txt = %q, err=%v", string(gotReport), err)
	}
	for _, mustBeGone := range []string{"gen/deleted [old].txt", "gen/stale [del].txt", "gen/renamed old.txt"} {
		if Exists(filepath.Join(wtDir, mustBeGone)) {
			t.Errorf("%s should have been deleted", mustBeGone)
		}
	}
	for _, mustExist := range []string{"gen/brand new [2026].txt", "gen/renamed new.txt", "gen/café plan.txt"} {
		if !Exists(filepath.Join(wtDir, mustExist)) {
			t.Errorf("%s should exist", mustExist)
		}
	}
}
