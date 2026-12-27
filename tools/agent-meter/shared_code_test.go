package meter

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// agent-coord and pr-coord are separate modules that each have a copy of this
// code. A fix in one copy belongs in the other; a function that has to differ
// is taken off the list.
var (
	sharedFuncs = strings.Fields(`stripAllEscapes stripANSI tuiSanitizeText tuiScanSGR tuiSkipEscape
		tuiRuneWidth tuiIsWideRune tuiDecodeKeys parseSGRMouse parseX10Mouse tuiEnterRaw tuiIsTTY
		tuiTermSize tuiWatchResize tuiSideBySide tuiFormatAge tuiSelectRow tuiNiceTop ResampleSeries
		RenderBrailleGraph brailleCellUp brailleLevel buildBrailleUpTable`)
	sharedFiles = map[string]string{ // name here -> name there
		"tui_termios_darwin.go": "tui_termios_darwin.go",
		"tui_termios_linux.go":  "tui_termios_linux.go",
		"tui_unix.go":           "tui_term_unix.go",
		"tui_windows.go":        "tui_term_windows.go",
	}
)

// packageFuncs returns the source of the functions in dir without comments,
// by name and file: platforms have their own version of some.
func packageFuncs(t *testing.T, dir string) map[string][]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil {
				var b bytes.Buffer
				if err := printer.Fprint(&b, token.NewFileSet(), fd); err != nil {
					t.Fatal(err)
				}
				out[fd.Name.Name] = append(out[fd.Name.Name], b.String())
			}
		}
	}
	return out
}

func TestCodeSharedWithPRCoordinatorIsTheSame(t *testing.T) {
	t.Parallel()
	other := filepath.Join("..", "pr-coordinator")
	if _, err := os.Stat(filepath.Join(other, "go.mod")); errors.Is(err, fs.ErrNotExist) {
		t.Skip("pr-coordinator's source is not next to this module")
	}
	here, there := packageFuncs(t, "."), packageFuncs(t, other)
	for _, name := range sharedFuncs {
		if a, b := strings.Join(here[name], "\n"), strings.Join(there[name], "\n"); a == "" || a != b {
			t.Errorf("%s differs from the copy in pr-coordinator (or is gone); change both", name)
		}
	}
	for name, otherName := range sharedFiles {
		a, errA := os.ReadFile(name)
		b, errB := os.ReadFile(filepath.Join(other, otherName))
		if errA != nil || errB != nil || !bytes.Equal(sharedFileBody(a), sharedFileBody(b)) {
			t.Errorf("%s differs from pr-coordinator/%s (%v, %v); change both", name, otherName, errA, errB)
		}
	}
}

// agent-meter and agent-coord are separate modules that share the TOML config
// parser and Unix socket staleness probe. Keep both copies identical so fixes
// in one module never drift from the other.
var sharedAgentCoordFuncs = strings.Fields(`parseTOML tomlArrayClosed stripTOMLComment
	hasUnterminatedTOMLString tomlKeys tomlTable tomlValue tomlInlineTable tomlArray
	isStaleUnixSocketErr`)

func TestCodeSharedWithAgentCoordIsTheSame(t *testing.T) {
	t.Parallel()
	other := filepath.Join("..", "agent-coord")
	if _, err := os.Stat(filepath.Join(other, "go.mod")); errors.Is(err, fs.ErrNotExist) {
		t.Skip("agent-coord's source is not next to this module")
	}
	here, there := packageFuncs(t, "."), packageFuncs(t, other)
	for _, name := range sharedAgentCoordFuncs {
		if a, b := strings.Join(here[name], "\n"), strings.Join(there[name], "\n"); a == "" || a != b {
			t.Errorf("%s differs from the copy in agent-coord (or is gone); change both", name)
		}
	}
}

// sharedFileBody drops CR and the package clause. pr-coord's copy lives in
// package prcoord; agent-coord's stays package main. The rest of the file matches.
func sharedFileBody(b []byte) []byte {
	b = bytes.ReplaceAll(b, []byte("\r"), nil)
	lines := bytes.Split(b, []byte("\n"))
	for i, line := range lines {
		if bytes.HasPrefix(line, []byte("package ")) {
			lines[i] = []byte("package shared")
			break
		}
	}
	return bytes.Join(lines, []byte("\n"))
}
