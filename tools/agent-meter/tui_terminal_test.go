package meter

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Every goroutine the TUI can start must put the terminal back when it panics:
// deferred functions of the main goroutine do not run then.
func TestTuiGoroutinesRestoreTerminalOnPanic(t *testing.T) {
	var files []string
	for _, pat := range []string{"tui*.go", "usage*.go", "fleet*.go", "quota*.go", "org_credits.go", "provider_status.go", "bedside_*.go", "jobs_bedside.go", "sessions.go"} {
		m, err := filepath.Glob(pat)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	fset := token.NewFileSet()
	found := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			g, ok := n.(*ast.GoStmt)
			if !ok {
				return true
			}
			found++
			guarded := false
			if lit, ok := g.Call.Fun.(*ast.FuncLit); ok {
				for _, st := range lit.Body.List {
					if d, ok := st.(*ast.DeferStmt); ok {
						if id, ok := d.Call.Fun.(*ast.Ident); ok && id.Name == "restoreTerminalOnPanic" {
							guarded = true
						}
					}
				}
			}
			if !guarded {
				t.Errorf("%s: goroutine without defer restoreTerminalOnPanic()", fset.Position(g.Pos()))
			}
			return true
		})
	}
	if found < 20 {
		t.Fatalf("only %d goroutines found; did the files move?", found)
	}
}

// tuiPanicChildEnv marks the re-run of the test binary that plays the TUI.
const tuiPanicChildEnv = "AGENT_COORD_TEST_TUI_PANIC"

// The child takes the terminal as cmdTUI does and panics in a goroutine; the
// process must end as a crash, with the terminal handed back before the trace.
func TestTuiBackgroundPanicHandsTerminalBack(t *testing.T) {
	if os.Getenv(tuiPanicChildEnv) == "1" {
		term := openTuiTerminal(os.Stdout, "ENTER;", "LEAVE;", func() { os.Stdout.WriteString("COOKED;") })
		warnf("state file unreadable")
		warnf("state file unreadable")
		go func() {
			defer restoreTerminalOnPanic()
			var status map[string]map[string]int
			status["leases"]["x"] = 1
		}()
		for i := 0; i < 2000; i++ {
			time.Sleep(5 * time.Millisecond)
			term.write("")
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestTuiBackgroundPanicHandsTerminalBack$")
	cmd.Env = append(os.Environ(), tuiPanicChildEnv+"=1")
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("child ended with %v, want a crash (2)\n%s", err, errs.String())
	}
	if got := out.String(); got != "ENTER;LEAVE;COOKED;" {
		t.Fatalf("terminal saw %q", got)
	}
	e := errs.String()
	if strings.Count(e, "state file unreadable") != 1 || !strings.Contains(e, "assignment to entry in nil map") ||
		!strings.Contains(e, "TestTuiBackgroundPanicHandsTerminalBack.func") {
		t.Fatalf("stderr = %s", e)
	}
}

func TestTuiTerminalClosesOnceAndStopsDrawing(t *testing.T) {
	var out bytes.Buffer
	restored := 0
	term := openTuiTerminal(&out, "in;", "out;", func() { restored++ })
	term.write("frame;")
	term.close()
	term.write("late frame;")
	term.close()
	if out.String() != "in;frame;out;" || restored != 1 || activeTuiTerminal.Load() != nil {
		t.Fatalf("terminal saw %q, raw mode left %d times", out.String(), restored)
	}
}
