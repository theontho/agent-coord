package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTOMLMultilineArrays(t *testing.T) {
	t.Parallel()
	text := `
# fleet config with multiline array and inline comments
[fleet]
hosts = [
  "local", # this host
  "mac@peer-1.ts.net",
  # comment line inside array
  "mac@peer-2.ts.net",
]

[quota]
hide_free = true
hide_providers = [
  "codex",
]
`
	data, err := parseTOML(text)
	if err != nil {
		t.Fatalf("parseTOML failed: %v", err)
	}
	fleet, ok := data["fleet"].(map[string]any)
	if !ok {
		t.Fatalf("missing [fleet] table: %#v", data)
	}
	hosts, ok := stringList(fleet["hosts"])
	if !ok || len(hosts) != 3 || hosts[0] != "local" || hosts[2] != "mac@peer-2.ts.net" {
		t.Fatalf("unexpected fleet.hosts: %#v", fleet["hosts"])
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(path)
	if len(cfg.Errors) != 0 {
		t.Fatalf("unexpected config errors: %v", cfg.Errors)
	}

	// Multiline resource labels array also parses cleanly through loadConfig.
	resText := `
[resources.cargo-build]
count = 2
labels = [
  "cargo build",
  "cargo test",
]
`
	if err := os.WriteFile(path, []byte(resText), 0o600); err != nil {
		t.Fatal(err)
	}
	resCfg := loadConfig(path)
	if len(resCfg.Errors) != 0 {
		t.Fatalf("unexpected resource config errors: %v", resCfg.Errors)
	}
	if r := resCfg.Resources["cargo-build"]; r == nil || r.Count != 2 || len(r.Labels) != 2 || r.Labels[1] != "cargo test" {
		t.Fatalf("unexpected resource config: %+v", r)
	}

	// Escaped quotes before '#' inside multiline array strings must not be stripped as comments.
	escData, err := parseTOML("[resources.build]\nlabels = [\n  \"echo \\\"#tag\\\"\", # trailing comment\n]\n")
	if err != nil {
		t.Fatalf("escaped quote before # failed: %v", err)
	}
	resTable := escData["resources"].(map[string]any)["build"].(map[string]any)
	labels, ok := stringList(resTable["labels"])
	if !ok || len(labels) != 1 || labels[0] != `echo "#tag"` {
		t.Fatalf("unexpected escaped labels: %#v", resTable["labels"])
	}

	// Strings crossing physical lines in multiline arrays must be rejected.
	if _, err := parseTOML("[resources.build]\nlabels = [\n  'cargo\n  build'\n]\n"); err == nil || !strings.Contains(err.Error(), "unterminated string") {
		t.Fatalf("expected unterminated string error for cross-line string, got %v", err)
	}

	// Unterminated multiline array must report an error on the opening line.
	if _, err := parseTOML("[fleet]\nhosts = [\n  \"local\"\n"); err == nil || !strings.Contains(err.Error(), "line 2: unterminated array") {
		t.Fatalf("expected unterminated array error on line 2, got %v", err)
	}
}

func TestHumanCapFormatsSmallPositiveSizesInMiB(t *testing.T) {
	t.Parallel()
	assertEq(t, humanCap(0), "0.0G")
	assertEq(t, humanCap(20*float64(MiB)), "20M")
	assertEq(t, humanCap(45*float64(MiB)), "45M")
	assertEq(t, humanCap(100*float64(MiB)), "0.1G")
	assertEq(t, humanCap(2*float64(GiB)), "2.0G")
}

func TestParseTOMLInlineTables(t *testing.T) {
	t.Parallel()
	text := `
[hosts]
lin-minipc = { ssh = "mac@lin-minipc.ts.net", machine = "minipc" }
win-minipc = { ssh = "mac@win-minipc.ts.net", machine = "minipc" }
rpi4-hermes = { ssh = "mac@rpi4-hermes.ts.net", disconnected = true }
"192.0.2.10" = { ssh = "user@192.0.2.10", disconnected = true }
`
	data, err := parseTOML(text)
	if err != nil {
		t.Fatalf("parseTOML inline tables failed: %v", err)
	}
	hosts := data["hosts"].(map[string]any)
	lin := hosts["lin-minipc"].(map[string]any)
	assertEq(t, lin["ssh"], "mac@lin-minipc.ts.net")
	assertEq(t, lin["machine"], "minipc")
	rpi := hosts["rpi4-hermes"].(map[string]any)
	assertEq(t, rpi["disconnected"], true)
	ipEntry := hosts["192.0.2.10"].(map[string]any)
	assertEq(t, ipEntry["ssh"], "user@192.0.2.10")
	assertEq(t, ipEntry["disconnected"], true)

	// loadConfig in agent-coord must accept [hosts] inline tables cleanly.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(path)
	if len(cfg.Errors) != 0 {
		t.Fatalf("unexpected loadConfig errors: %v", cfg.Errors)
	}
}
