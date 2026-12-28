package meter

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestMain(m *testing.M) {
	runtime, err := os.MkdirTemp("", "agent-meter-test-")
	if err != nil {
		panic(err)
	}
	home := filepath.Join(runtime, "home")
	_ = os.MkdirAll(home, 0o700)
	SocketPath = filepath.Join(runtime, filepath.Base(SocketPath))
	StateFile = filepath.Join(runtime, "state", "state.json")
	HistoryFile = filepath.Join(runtime, "state", "history.jsonl")
	ConfigFile = filepath.Join(runtime, "config", "agent-coord", "config.toml")
	defaultFleetConfigFile = ConfigFile
	for name, value := range map[string]string{
		"HOME": home, "USERPROFILE": home,
		"APPDATA":             filepath.Join(home, "AppData", "Roaming"),
		"LOCALAPPDATA":        filepath.Join(home, "AppData", "Local"),
		"XDG_CONFIG_HOME":     filepath.Join(runtime, "config"),
		"XDG_STATE_HOME":      filepath.Join(home, ".local", "state"),
		"XDG_DATA_HOME":       filepath.Join(home, ".local", "share"),
		"AGENT_COORD_BEDSIDE": "0",
	} {
		_ = os.Setenv(name, value)
	}
	for _, name := range []string{
		"AGENT_COORD_CONFIG", "AGENT_METER_CONFIG", "AGENT_QUOTA_CONFIG", "AGENT_TOP_CONFIG",
		"AGENT_COORD_FLEET_HOSTS", "AGENT_COORD_STATE_DIR", "AGENT_METER_STATE_DIR",
		"AGENT_COORD_RUNTIME_DIR",
		"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GROK_HOME", "GEMINI_CLI_HOME",
		"AMP_DATA_DIR", "HERMES_HOME", "PI_CODING_AGENT_DIR", "DSH_HOME",
	} {
		_ = os.Unsetenv(name)
	}
	code := m.Run()
	_ = os.RemoveAll(runtime)
	os.Exit(code)
}

// isolateHome points HOME, USERPROFILE, Windows AppData, and XDG directories
// into home so tests never pick up real host VS Code / agent directories.
func isolateHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
}

func assertEq[T comparable](t *testing.T, got, want T, msg ...any) {
	t.Helper()
	if got != want {
		if len(msg) > 0 {
			t.Fatalf("%v: got %v, want %v", msg[0], got, want)
		}
		t.Fatalf("got %v, want %v", got, want)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-7 }

func itoa64(v int64) string { return strconv.FormatInt(v, 10) }

func setConst[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func captureOutput(t *testing.T) (*bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	oldOut, oldErr := stdout, stderr
	stdout, stderr = &outBuf, &errBuf
	t.Cleanup(func() { stdout, stderr = oldOut, oldErr })
	return &outBuf, &errBuf
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "am-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
