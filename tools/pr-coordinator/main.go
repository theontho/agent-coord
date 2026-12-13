// Command pr-coord operates one configured pull request coordination project.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var stateCommands = []string{"agent", "ask", "answers", "pr", "log", "headline", "machine", "run-state", "cert-state", "sync"}

type commandSpec struct{ name, desc string }

// moduleCommands are implemented in the modules (COMMANDS in Python), in
// help order. Implementations register themselves in commandImpls.
var moduleCommands = []commandSpec{
	{"dashboard", "serve the PR, lifecycle and test pages"},
	{"azure-budget", "show or refresh Azure credit estimates"},
	{"train", "hand ready PRs to the landing train"},
	{"lane", "reserve a conflict-free generated-files lane"},
	{"cert", "certify a worktree at the exact published head"},
	{"cert-pr", "certify a PR from a managed worktree"},
	{"rt", "run tests against a synchronized remote copy"},
	{"nearest-tests", "select tests for changed files"},
	{"events", "wait for the next unseen batch of coordinator events"},
	{"event-collect", "collect coordinator events continuously"},
	{"tests", "build or refresh test inventory"},
	{"reports", "collect JUnit reports"},
	{"report", "write weekly system-efficiency metrics"},
	{"triage", "list PR landing metadata as JSON lines"},
	{"graph", "refresh conflict and dependency graph"},
	{"lifecycle", "refresh lifecycle evidence"},
	{"hosts", "refresh host leases and workloads"},
	{"yield-runners", "yield hosted runner slots to priority PRs"},
	{"cancel-stale", "cancel work superseded by newer owner PR heads"},
	{"reconcile", "reconcile interrupted certification jobs"},
	{"worktree-clean", "archive and remove specified clean worktrees"},
}

var localCommands = []commandSpec{
	{"migrate", "copy old coordinator datasets without overwriting existing files"},
	{"status", "show local data locations and status"},
	{"run", "run dashboard and read-only collectors (or opt into landing)"},
	{"collect", "refresh host, PR lifecycle and dependency datasets"},
	{"supervise", "run the auto-enqueue loop"},
	{"capacity", "wait for priority holds and run the project's CI capacity gate"},
	{"release-hold", "wait for a PR to merge, then remove the manual hold"},
	{"host-back", "wait for a configured SSH host to become reachable"},
	{"answer", "record an answer to an owner or agent question"},
	{"agent-questions", "list or answer queued implementer questions"},
	{"handoff", "submit an eligible ready PR using its local branch worktree"},
	{"watch-draft", "wait for exact-head draft review and certification"},
	{"finish-draft", "adopt an owner or allowlisted bot PR after review and certification"},
	{"remote-agent", "launch, list, tail or stop a configured remote implementer"},
	{"agent-env", "hold a credential from stdin in memory for a host's agents"},
}

// commandImpls maps a command name to its implementation. Modules register
// in init(); args exclude the command name, and progName is "pr-coord CMD".
var commandImpls = map[string]func(args []string) int{}

func registerCommand(name string, fn func(args []string) int) { commandImpls[name] = fn }

func localDesc(name string) string {
	for _, c := range localCommands {
		if c.name == name {
			return c.desc
		}
	}
	return ""
}

var datasets = []string{
	"state.json", "questions.json", "agent_questions.json", "train.json", "events_seen.json",
	"events_journal.json", "triage.jsonl", "lifecycle.json", "lifecycle-cache.json",
	"lifecycle-coord-history.json", "tests_inventory.json", "tests_inventory_activity.json",
	"tests_inventory_git.json", "tests_inventory_reports.json", "tests_inventory_run_list.json",
	"yield_cancelled.json", "events_known.json", "events_known.txt",
}
var cacheDirs = []string{"tests_inventory_annotations", "tests_inventory_reports", "tests_inventory_runs"}
var liveMarkers = map[string]bool{"hold": true, "yield": true, "lane.holders": true, "lane.priority": true, "lane.top": true}

func isRelativeTo(path, base string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func migrate(args []string) int {
	parser := NewParser(localDesc("migrate"))
	parser.Add("--from").SetDest("source").SetRequired(true)
	ns := parser.Parse(args)
	source := expandUser(ns.Str("source"))
	abs, _ := filepath.Abs(source)
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		panic(FromOSError(err, abs))
	}
	source = real
	data := P.Data
	if source == data || isRelativeTo(data, source) || isRelativeTo(source, data) {
		parser.Error("source and destination must be separate directories")
	}
	sorted := append([]string(nil), datasets...)
	sort.Strings(sorted)
	var paths []string
	for _, name := range sorted {
		paths = append(paths, filepath.Join(source, name))
	}
	caches := append([]string(nil), cacheDirs...)
	sort.Strings(caches)
	for _, name := range caches {
		root := filepath.Join(source, name)
		var found []string
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".json") {
				found = append(found, path)
			}
			return nil
		})
		paths = append(paths, found...)
	}
	if entries, err := os.ReadDir(filepath.Join(source, "locks")); err == nil {
		for _, e := range entries {
			if liveMarkers[e.Name()] || strings.HasPrefix(e.Name(), "jumped-") {
				paths = append(paths, filepath.Join(source, "locks", e.Name()))
			}
		}
	}
	copied, skipped := 0, 0
	WithLock("migrate.lock", false, "", func() {
		for _, path := range paths {
			if !IsFile(path) || IsSymlink(path) || !isRelativeTo(Resolve(path), source) {
				continue
			}
			legacy := path == filepath.Join(source, "events_known.txt")
			rel, _ := filepath.Rel(source, path)
			target := filepath.Join(data, rel)
			if legacy {
				target = filepath.Join(data, "events_known.json")
			}
			if Exists(target) || IsSymlink(target) {
				skipped++
				continue
			}
			MkdirMode(filepath.Dir(target), 0o700, true, true)
			stage := filepath.Join(filepath.Dir(target), ".migrate-"+UUID4Hex())
			func() {
				defer os.Remove(stage)
				f, err := os.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if err != nil {
					panic(FromOSError(err, stage))
				}
				if legacy {
					names := []any{}
					for _, line := range splitLines(ReadText(path)) {
						if name := strings.TrimSpace(line); name != "" {
							names = append(names, name)
						}
					}
					_, err = f.WriteString(JSONCompact(names))
				} else {
					var src *os.File
					src, err = os.Open(path)
					if err == nil {
						_, err = io.Copy(f, src)
						src.Close()
					}
				}
				f.Close()
				Check(err)
				if err := os.Link(stage, target); err == nil {
					copied++
				} else if os.IsExist(err) {
					skipped++
				} else {
					panic(FromOSError(err, target))
				}
			}()
		}
	})
	fmt.Fprintf(app.Stdout, "Copied %d files; kept %d existing files in %s.\n", copied, skipped, data)
	return 0
}

// splitLines is str.splitlines().
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func runStack(ctx context.Context, args []string) int {
	parser := NewParser(localDesc("run"))
	parser.Add("--landing").SetAction("store_true").SetHelp("also supervise, run train and yield/cancel GitHub jobs")
	parser.Add("--bind")
	parser.Add("--port").SetType("int")
	parser.Add("--read-only").SetAction("store_true")
	flags := parser.Parse(args)
	dashboard := []string{"dashboard"}
	if v := flags["bind"]; v != nil {
		dashboard = append(dashboard, "--bind", PyStr(v))
	}
	if v := flags["port"]; v != nil {
		dashboard = append(dashboard, "--port", PyStr(v))
	}
	if flags.Bool("read_only") {
		dashboard = append(dashboard, "--read-only")
	}
	commands := [][]string{dashboard, {"collect"}, {"event-collect"}}
	if Truthy(P.Get("efficiency", "weekly", false)) {
		commands = append(commands, []string{"report", "--weekly"})
	}
	if flags.Bool("landing") {
		landingAssertOwner()
		commands[1] = append(commands[1], "--mutate")
		commands = append(commands, []string{"supervise"}, []string{"train", "run"})
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	type child struct {
		name string
		proc Process
		code int
		done chan struct{}
	}
	var children []*child
	terms := make(chan os.Signal, 1)
	signal.Notify(terms, syscall.SIGTERM)
	defer signal.Stop(terms)
	defer func() {
		for _, c := range children {
			c.proc.Signal(sigTERM)
		}
		for _, c := range children {
			select {
			case <-c.done:
			case <-time.After(10 * time.Second):
				c.proc.Signal(sigKILL)
				<-c.done
			}
		}
	}()
	release := Locked("stack.lock", false, "")
	defer release()
	for _, command := range commands {
		argv := CLI(command...)
		proc, err := app.Runner.Start(context.WithoutCancel(ctx), &Cmd{Args: argv, Stdin: app.Stdin, Stdout: app.Stdout, Stderr: app.Stderr, NewSession: true})
		if err != nil {
			panic(FromOSError(err, argv[0]))
		}
		c := &child{name: command[0], proc: proc, done: make(chan struct{})}
		go func() { c.code, _ = proc.Wait(); close(c.done) }()
		children = append(children, c)
	}
	for {
		for _, c := range children {
			select {
			case <-c.done:
				panic(RuntimeError(fmt.Sprintf("%s exited with status %d; stopping stack", c.name, c.code)))
			default:
			}
		}
		select {
		case <-terms:
			return 0
		case <-ctx.Done():
			return 0
		case <-time.After(time.Second):
		}
	}
}

func extraCommand(command string, args []string) int {
	parser := NewParser(localDesc(command))
	switch command {
	case "capacity":
		for _, a := range args {
			if a == "--help" || a == "-h" {
				parser.PrintHelp()
				return 0
			}
		}
		for landingPaused() {
			app.Clock.Sleep(120 * time.Second)
		}
		capacity := P.Command("landing", "ci_capacity", nil, nil)
		if len(capacity) == 0 {
			return 0
		}
		return Run(append(capacity, args...), RunOpts{Cwd: P.Checkout}).Code
	case "status":
		parser.Parse(args)
		fmt.Fprintln(app.Stdout, JSONIndent(NewMap(
			"project", P.Name,
			"repo", P.Repo,
			"config", P.ConfigFile,
			"data", P.Data,
			"hold", landingPaused(),
			"state", Load(filepath.Join(P.Data, "state.json"), NewMap()),
			"train", Load(filepath.Join(P.Data, "train.json"), []any{}),
		), 1))
	case "host-back":
		parser.Add("host").SetChoices(P.Hosts.Keys())
		host := parser.Parse(args).Str("host")
		ssh := P.SSH(host)
		for len(ssh) > 0 && Run(append(append([]string{}, ssh...), "true"), RunOpts{Capture: true, Timeout: 30}).Code != 0 {
			app.Clock.Sleep(120 * time.Second)
		}
		fmt.Fprintf(app.Stdout, "%s is reachable\n", host)
	case "release-hold":
		parser.Add("pr").SetType("int")
		pr := parser.Parse(args).Int("pr")
		for {
			if v, _ := landingJSONGh("pr", "view", strconv.Itoa(pr), "--json", "state").(*Map); v.Str("state") == "MERGED" {
				break
			}
			app.Clock.Sleep(120 * time.Second)
		}
		Unlink(filepath.Join(P.Data, "locks/hold"))
		return Run(CLI("log", fmt.Sprintf("#%d merged; released fast-track hold", pr)), RunOpts{}).Code
	case "answer", "agent-questions":
		agent := command == "agent-questions"
		id := parser.Add("id")
		if agent {
			id.SetNargs("?")
		}
		parser.Add("answer").SetNargs("*")
		options := parser.Parse(args)
		if options["id"] == nil {
			fmt.Fprintln(app.Stdout, JSONIndent(Load(filepath.Join(P.Data, "agent_questions.json"), []any{}), 1))
			return 0
		}
		answer := options.List("answer")
		if len(answer) == 0 {
			parser.Error("provide the answer")
		}
		qid := options.Str("id")
		update := func(rows []any) []any {
			for _, r := range rows {
				row, _ := r.(*Map)
				if row != nil && PyStr(row.Get("id")) == qid {
					row.UpdateKV("answer", strings.Join(answer, " "), "answered_at", Strftime("%Y-%m-%d %H:%M", app.Clock.Now()))
					return rows
				}
			}
			return nil
		}
		if !agent && Questions(false, update) != nil {
			return 0
		}
		if Questions(true, update) == nil {
			panic(ValueError("unknown question " + qid))
		}
	}
	return 0
}

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Environ(), os.Stdin, os.Stdout, os.Stderr))
}

// runMain is the Python main(): it returns the process exit status.
func runMain(ctx context.Context, argv []string) (code int) {
	var order []string
	help := map[string]string{}
	for _, c := range moduleCommands {
		order = append(order, c.name)
		help[c.name] = c.desc
	}
	for _, c := range localCommands {
		order = append(order, c.name)
		help[c.name] = c.desc
	}
	for _, c := range stateCommands {
		order = append(order, c)
		help[c] = "read or update coordinator state"
	}
	var epilog strings.Builder
	epilog.WriteString("Commands:\n")
	for i, n := range order {
		if i > 0 {
			epilog.WriteString("\n")
		}
		fmt.Fprintf(&epilog, "  %-17s %s", n, help[n])
	}
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		e := asPyErr(r)
		switch {
		case e.Type == "SystemExit":
			code = e.Code
		case e.Type == "KeyboardInterrupt":
			code = 130
		case e.IsA("OSError"), e.IsA("ValueError"), e.IsA("RuntimeError"), e.IsA("KeyError"), e.IsA("SubprocessError"):
			fmt.Fprintf(app.Stderr, "pr-coord: %s\n", e.Msg)
			code = 1
		default:
			fmt.Fprintf(app.Stderr, "Traceback (most recent call last):\n%s\n%s: %s\n", debug.Stack(), e.Type, e.Msg)
			code = 1
		}
	}()
	progName = "pr-coord"
	parser := NewParser("Operate one configured pull request coordination project.")
	parser.RawText = true
	parser.Epilog = epilog.String()
	project := app.Getenv("PR_COORD_PROJECT")
	if project == "" {
		project = "default"
	}
	parser.Add("--project").SetDefault(project)
	parser.Add("--config").SetHelp("override project TOML path")
	parser.Add("--data-dir").SetHelp("override project data directory")
	parser.Add("command").SetChoices(order)
	parser.Add("args").SetNargs(nargsRemainder)
	opts := parser.Parse(argv)
	cmd := opts.Str("command")
	args := opts.List("args")
	if args == nil {
		args = []string{}
	}
	helpArgs := args
	for i, a := range args {
		if a == "--" {
			helpArgs = args[:i]
			break
		}
	}
	helpOnly := false
	for _, a := range helpArgs {
		if a == "--help" || a == "-h" {
			helpOnly = true
		}
	}
	p, perr := NewProject(opts.Str("project"), ProjectOpts{
		ConfigFile: opts.Str("config"), DataDir: opts.Str("data_dir"), Required: !helpOnly, ReadConfig: true,
	})
	if perr != nil {
		panic(perr)
	}
	P = p
	if !helpOnly {
		P.Prepare()
	}
	progName = "pr-coord " + cmd
	if _, ok := help[cmd]; ok && isModuleCommand(cmd) {
		if cmd == "cancel-stale" || cmd == "yield-runners" {
			if helpOnly {
				fmt.Fprintln(app.Stdout, help[cmd])
				return 0
			}
			landingAssertOwner()
		}
		return dispatch(cmd, args)
	}
	for _, s := range stateCommands {
		if s == cmd {
			op := cmd
			if cmd == "run-state" {
				op = "run"
			} else if cmd == "cert-state" {
				op = "cert"
			}
			return coordMain(append([]string{op}, args...))
		}
	}
	switch cmd {
	case "migrate":
		return migrate(args)
	case "run":
		return runStack(ctx, args)
	case "supervise", "collect", "handoff", "watch-draft", "finish-draft", "remote-agent", "agent-env":
		return dispatch(cmd, args)
	}
	return extraCommand(cmd, args)
}

func isModuleCommand(cmd string) bool {
	for _, c := range moduleCommands {
		if c.name == cmd {
			return true
		}
	}
	return false
}

func dispatch(cmd string, args []string) int {
	fn, ok := commandImpls[cmd]
	if !ok {
		panic(RuntimeError(cmd + " is not available in this build"))
	}
	return fn(args)
}

// onceValue caches a computed value (functools.lru_cache on a no-arg call).
func onceValue[T any](fn func() T) func() T {
	var once sync.Once
	var v T
	return func() T {
		once.Do(func() { v = fn() })
		return v
	}
}
