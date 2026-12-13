package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestParseAgentArgs(t *testing.T) {
	for _, c := range []struct {
		argv    []string
		name    string
		command []string
		err     string
	}{
		{[]string{"--", "claude", "--resume", "-x"}, "", []string{"claude", "--resume", "-x"}, ""},
		{[]string{"--name", "pi", "--", "node", "pi.js"}, "pi", []string{"node", "pi.js"}, ""},
		{[]string{"--name=gem", "gemini", "--", "x"}, "gem", []string{"gemini", "--", "x"}, ""},
		{[]string{"codex", "--name", "x"}, "", []string{"codex", "--name", "x"}, ""},
		{[]string{"--"}, "", nil, "required: CMD"},
		{[]string{}, "", nil, "required: CMD"},
		{[]string{"--name"}, "", nil, "expected one argument"},
		{[]string{"--bogus", "--", "x"}, "", nil, "unrecognized"},
	} {
		name, command, err := parseAgentArgs(c.argv)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: err %v, want %q", c.argv, err, c.err)
			}
			continue
		}
		if err != nil || name != c.name || !reflect.DeepEqual(command, c.command) {
			t.Errorf("%q: got %q %q %v", c.argv, name, command, err)
		}
	}
	if _, _, err := parseAgentArgs([]string{"-h"}); !errors.Is(err, errHelp) {
		t.Errorf("-h: %v", err)
	}
}

func TestAgentUnitName(t *testing.T) {
	for in, want := range map[string]string{
		"claude":                 "agent-claude-42",
		"/opt/bin/cursor-agent":  "agent-cursor-agent-42",
		"Gemini.EXE":             "agent-gemini-42",
		"gpt5_cli":               "agent-gpt-cli-42",
		"123":                    "agent-cli-42",
		"coord":                  "agent-cli-coord-42",
		"coord-x":                "agent-cli-coord-x-42",
		strings.Repeat("a", 100): "agent-" + strings.Repeat("a", 48) + "-42",
	} {
		got := agentUnitName(in, 42)
		if got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
		// The command memory guard must recognise every agent scope.
		if !guardPattern.MatchString(got+".scope") || strings.HasPrefix(got, ScopePrefix) {
			t.Errorf("%q: %q does not match the guard's agent scope pattern", in, got)
		}
	}
}

// guardPattern is platform_linux.go's agentScopePattern (Linux-only).
var guardPattern = regexp.MustCompile(`^agent-([a-z][a-z-]*)-([1-9]\d*)\.scope$`)

// fakeLinux sets up a Linux-like host: cgroup v2 at a temp root, this
// process in group, a user bus, and a fake systemd-run that records its
// arguments in log and runs CMD (as systemd-run --scope does); it rejects
// --expand-environment when old is set, and fails every call when broken.
func fakeLinux(t *testing.T, group string, old, broken bool) (log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	useGOOS(t, "linux")
	dir := t.TempDir()
	root := filepath.Join(dir, "cgroup")
	_ = os.MkdirAll(root, 0o755)
	_ = os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644)
	oldRoot, oldFile := CgroupRoot, agentCgroupFile
	CgroupRoot, agentCgroupFile = root, filepath.Join(dir, "self-cgroup")
	_ = os.WriteFile(agentCgroupFile, []byte("0::"+group+"\n"), 0o644)
	runDir := filepath.Join(dir, "run")
	_ = os.MkdirAll(runDir, 0o755)
	_ = os.WriteFile(filepath.Join(runDir, "bus"), nil, 0o600)
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o755)
	log = filepath.Join(dir, "systemd-run.log")
	script := "#!/bin/sh\necho \"$*\" >>'" + log + "'\n"
	if broken {
		script += "echo 'Failed to add PIDs to scope: Permission denied' >&2\nexit 1\n"
	}
	if old {
		script += "case \"$*\" in *--expand-environment*) echo 'unrecognized option' >&2; exit 1;; esac\n"
	}
	script += "while [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n"
	_ = os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(script), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	oldRuntime := RuntimeDir
	RuntimeDir = filepath.Join(dir, "ac")
	t.Cleanup(func() { CgroupRoot, agentCgroupFile, RuntimeDir = oldRoot, oldFile, oldRuntime })
	return log
}

// captureExec records what cmdAgent would exec.
func captureExec(t *testing.T) *[]string {
	t.Helper()
	var got []string
	old := agentExec
	agentExec = func(path string, argv []string) error {
		got = append([]string{path}, argv...)
		return errors.New("captured")
	}
	t.Cleanup(func() { agentExec = old })
	return &got
}

func runAgent(t *testing.T, argv ...string) (int, string) {
	t.Helper()
	var e bytes.Buffer
	oldErr := stderr
	stderr = &e
	defer func() { stderr = oldErr }()
	return cmdAgent(argv), e.String()
}

func TestAgentPlacesInAgentsSlice(t *testing.T) {
	log := fakeLinux(t, "/user.slice/user-1000.slice/user@1000.service/app.slice/tmux.scope", false, false)
	got := captureExec(t)
	runAgent(t, "--", "sh", "-c", "echo $HOME")
	pid := strconv.Itoa(os.Getpid())
	want := []string{"--user", "--scope", "--quiet", "--collect", "--expand-environment=no",
		"-p", "ManagedOOMPreference=avoid", "--slice=agents.slice", "--unit=agent-sh-" + pid, "--", "sh", "-c", "echo $HOME"}
	if len(*got) < 2 || filepath.Base((*got)[0]) != "systemd-run" || (*got)[1] != "systemd-run" ||
		!reflect.DeepEqual((*got)[2:], want) {
		t.Fatalf("exec %q, want systemd-run %q", *got, want)
	}
	probe, _ := os.ReadFile(log)
	if want := "--user --scope --quiet --collect --expand-environment=no -p ManagedOOMPreference=avoid --slice=agents.slice --unit=probe-agent-sh-" + pid + " -- true\n"; string(probe) != want {
		t.Errorf("probe %q, want %q", probe, want)
	}
}

func TestAgentOldSystemdWithoutExpandEnvironment(t *testing.T) {
	fakeLinux(t, "/user.slice/user-1000.slice/session-3.scope", true, false)
	got := captureExec(t)
	runAgent(t, "--name", "Claude", "--", "sh", "-c", "true")
	joined := strings.Join(*got, " ")
	if strings.Contains(joined, "--expand-environment") || strings.Contains(joined, "ManagedOOM") || !strings.Contains(joined, "--unit=agent-claude-"+strconv.Itoa(os.Getpid())+" -- sh -c true") {
		t.Errorf("exec %q", *got)
	}
}

func TestAgentFallsBackWhenPlacementFails(t *testing.T) {
	fakeLinux(t, "/user.slice/user-1000.slice/session-3.scope", false, true)
	got := captureExec(t)
	_, warn := runAgent(t, "--", "sh", "-c", "true")
	if (*got)[1] != "sh" || len(*got) != 4 {
		t.Errorf("exec %q, want sh directly", *got)
	}
	if !strings.Contains(warn, "running without agents.slice") || !strings.Contains(warn, "Permission denied") {
		t.Errorf("warning %q", warn)
	}
	// Once per reason.
	if _, warn = runAgent(t, "--", "sh", "-c", "true"); strings.Contains(warn, "agents.slice") {
		t.Errorf("second warning %q", warn)
	}
}

func TestAgentNestedOrLeasedSkipsPlacement(t *testing.T) {
	for _, group := range []string{
		"/user.slice/user-1000.slice/user@1000.service/agents.slice/agent-claude-7.scope",
		"/user.slice/user-1000.slice/user@1000.service/app.slice/agent-coord-L3-9.scope",
	} {
		t.Run(filepath.Base(group), func(t *testing.T) {
			log := fakeLinux(t, group, false, false)
			got := captureExec(t)
			_, warn := runAgent(t, "--", "sh", "-c", "true")
			if (*got)[1] != "sh" || strings.Contains(warn, "agents.slice") {
				t.Errorf("exec %q, warning %q", *got, warn)
			}
			if _, err := os.Stat(log); err == nil {
				t.Errorf("systemd-run was called")
			}
		})
	}
}

func TestAgentElsewhereJustExecs(t *testing.T) {
	for _, osName := range []string{"darwin", "windows"} {
		t.Run(osName, func(t *testing.T) {
			useGOOS(t, osName)
			oldRuntime := RuntimeDir
			RuntimeDir = t.TempDir()
			t.Cleanup(func() { RuntimeDir = oldRuntime })
			got := captureExec(t)
			self, _ := os.Executable()
			_, warn := runAgent(t, "--", self, "a b", "$X")
			if !reflect.DeepEqual(*got, []string{self, self, "a b", "$X"}) {
				t.Errorf("exec %q", *got)
			}
			if !strings.Contains(warn, "no agents.slice on "+osName) {
				t.Errorf("warning %q", warn)
			}
		})
	}
	if code, _ := runAgent(t, "--", "no-such-agent-cli-xyz"); code != 127 {
		t.Errorf("missing CMD: exit %d, want 127", code)
	}
}

// The real exec: PID, arguments and exit status pass through, and a signal
// that kills CMD kills "agent-coord agent".
func TestAgentExecPassesThrough(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("exec is POSIX; Windows waits and exits with the status")
	}
	self, _ := os.Executable()
	agent := func(script string, args ...string) (*exec.Cmd, *bytes.Buffer) {
		cmd := exec.Command(self, append([]string{"agent", "--", "sh", "-c", script, "sh"}, args...)...)
		var o bytes.Buffer
		cmd.Stdout = &o
		cmd.Env = append(os.Environ(), "AGENT_COORD_TEST_CLI=1",
			"XDG_RUNTIME_DIR="+t.TempDir(), "AGENT_COORD_RUNTIME_DIR="+t.TempDir())
		return cmd, &o
	}
	cmd, o := agent(`echo "$$"; printf '<%s>' "$@"; exit 7`, "a b", "$HOME", "")
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("exit %v, want 7", err)
	}
	lines := strings.SplitN(o.String(), "\n", 2)
	if lines[0] != strconv.Itoa(cmd.Process.Pid) || lines[1] != "<a b><$HOME><>" {
		t.Errorf("output %q (pid %d)", o.String(), cmd.Process.Pid)
	}
	cmd, _ = agent(`kill -TERM $$`)
	err = cmd.Run()
	if !errors.As(err, &exit) {
		t.Fatalf("signal: %v", err)
	}
	if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Errorf("status %v, want killed by SIGTERM", exit)
	}
}
