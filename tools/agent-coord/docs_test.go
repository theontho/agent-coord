package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// undocumentedOptions are internal: agent-coord passes them to itself.
var undocumentedOptions = map[string]bool{"run --managed-unit": true}

// Every option a subcommand takes is in --help. (Agents know only what it
// says.)
func TestHelpNamesEveryOption(t *testing.T) {
	for _, action := range subcommands {
		if !regexp.MustCompile(`agent-coord .*\b`+action+`\b`).MatchString(helpText) && action != "fleet-export" && action != "top" {
			t.Errorf("--help does not mention %s", action)
		}
		opts, _ := optionsFor(action)
		for _, o := range opts {
			if action == "fleet-export" || undocumentedOptions[action+" "+o.name] {
				continue
			}
			if !regexp.MustCompile(regexp.QuoteMeta(o.name) + `\b`).MatchString(helpText) {
				t.Errorf("--help does not mention %s %s", action, o.name)
			}
		}
	}
}

// scripts/release-tag names releases by a hash of the sources, and
// skill-dump's source_hash looks for that name: the value here came from
// both. If this fails, change skill-dump too, or hosts find no release.
func TestReleaseTagHashIsWhatSkillDumpExpects(t *testing.T) {
	if windows {
		t.Skip("needs bash")
	}
	dir := t.TempDir()
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "release-tag"))
	if err != nil {
		t.Skip("not in the repository: ", err)
	}
	for name, text := range map[string]string{
		"scripts/release-tag": string(script), "tools/t/a.go": "package t\r\n", "tools/t/a_test.go": "package t\n",
		"tools/t/go.mod": "module t\n", "tools/t/sub/b.go": "package sub\n", "tools/t/testdata/c.go": "x", "tools/t/README.md": "y",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	got, err := exec.Command("bash", filepath.Join(dir, "scripts", "release-tag"), "t").Output()
	if err != nil {
		t.Fatal(err)
	}
	assertEq(t, strings.TrimSpace(string(got)), "t-ef2e71a8cebb93a2")
}

func TestBuildReleaseTargetsIncludeWindowsARM64(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "build-release"))
	if err != nil {
		t.Skip("not in the repository: ", err)
	}
	script := string(raw)
	for _, target := range []string{
		"linux/amd64",
		"linux/arm64",
		"darwin/amd64",
		"darwin/arm64",
		"windows/amd64",
		"windows/arm64",
	} {
		assertContains(t, script, target)
	}
}

func TestClientsNoticeAServiceOfAnotherVersion(t *testing.T) {
	f := newFixture(t)
	assertEq(t, f.c.Handle(m("op", "ping"))["protocol"], any(ProtocolVersion))
	_, errs := captureOutput(t)
	warnProtocol(m("id", "L1"))
	warnProtocol(m("protocol", float64(ProtocolVersion)))
	assertEq(t, errs.String(), "")
	warnProtocol(m("protocol", float64(ProtocolVersion+1)))
	assertContains(t, errs.String(), "newer than this client")
}
