//go:build integration

package prcoord

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The real binary serves the dashboard on an ephemeral port.
func TestDashboardBinaryServesPages(t *testing.T) {
	t.Parallel()
	c := NewIntegrationFixture(t)
	agentsDashboardData(c)
	server := c.Background("dashboard", "--port", "0")
	var url string
	c.WaitUntil(func() bool {
		out, _ := server.Output()
		line, _, ok := strings.Cut(out, "\n")
		url, _ = strings.CutPrefix(line, "Dashboard: ")
		return ok
	})
	for _, path := range []string{"/", "/lifecycle", "/tests", "/efficiency", "/state.json"} {
		client := http.Client{Timeout: 30 * time.Second}
		resp, err := client.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(body) == 0 {
			t.Fatalf("%s: %d %q", path, resp.StatusCode, body)
		}
	}
	server.Terminate()
	if _, _, _, ok := server.Wait(15 * time.Second); !ok {
		t.Fatal("dashboard did not stop")
	}
}

func TestGitDirtyDetectionAgainstRealRepo(t *testing.T) {
	t.Parallel()
	realRepo := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", realRepo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	tracked := filepath.Join(realRepo, "hello.txt")
	if err := os.WriteFile(tracked, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "hello.txt")
	runGit("commit", "-m", "init")
	if lookupGitDirtyInDir(realRepo) {
		t.Fatal("clean repo reported dirty")
	}
	if err := os.WriteFile(tracked, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !lookupGitDirtyInDir(realRepo) {
		t.Fatal("modified tracked file not detected as dirty")
	}
}
