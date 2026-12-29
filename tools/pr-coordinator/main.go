// Package prcoord implements the pr-coord command line.
package prcoord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

var stateCommands = []string{"agent", "ask", "answers", "pr", "log", "headline", "machine", "run-state", "cert-state", "sync"}

type commandSpec struct{ name, desc string }

// moduleCommands are implemented in the modules, in
// help order. Implementations register themselves in commandImpls.
var moduleCommands = []commandSpec{
	{"tui", "interactive bedside-styled terminal dashboard"},
	{"top", "alias for tui"},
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
	{"migrate-data", "rewrite this project's data files into the current format (once per host)"},
	{"status", "show local data locations and status"},
	{"run", "run dashboard and read-only collectors (or opt into landing)"},
	{"collect", "refresh host, PR lifecycle and dependency datasets"},
	{"prune", "drop old records of closed PRs and finished work (collect runs it daily)"},
	{"supervise", "run the auto-enqueue loop"},
	{"capacity", "wait for priority holds and run the project's CI capacity gate"},
	{"release-hold", "wait for a PR to merge, then remove the manual hold"},
	{"host-back", "wait for a configured SSH host to become reachable"},
	{"answer", "record an answer to an owner or agent question"},
	{"agent-questions", "list or answer queued implementer questions"},
	{"handoff", "submit an eligible ready PR using its local branch worktree"},
	{"watch-draft", "wait for exact-head draft review and certification"},
	{"finish-draft", "adopt an owner or allowlisted bot PR after review and certification"},
	{"retry-reset", "clear a PR's retry records after fixing the cause outside its inputs"},
	{"remote-agent", "launch, list, tail or stop a configured remote implementer"},
	{"agent-env", "hold a credential from stdin in memory for a host's agents"},
}

// commandImpls maps a command name to its implementation. Modules register
// in init(); args exclude the command name.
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
	cl := newCommandLine("migrate", "", localDesc("migrate"))
	from := cl.String("from", "", "old data `directory` to copy from (required)")
	if _, err := cl.Parse(args); err != nil {
		return cl.Fail(err)
	}
	if *from == "" {
		return cl.Fail(usagef("--from is required"))
	}
	source := expandUser(*from)
	abs, _ := filepath.Abs(source)
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return fail(err)
	}
	source = real
	data := P.Data
	if source == data || isRelativeTo(data, source) || isRelativeTo(source, data) {
		return cl.Fail(usagef("source and destination must be separate directories"))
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
	release, err := lockFile(filepath.Join(P.Data, "locks", "migrate.lock"), false)
	if err != nil {
		return fail(err)
	}
	defer release()
	copied, skipped, err := migrateCopy(source, data, paths)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(app.Stdout, "Copied %d files; kept %d existing files in %s.\n", copied, skipped, data)
	return 0
}

// migrateCopy copies the data files at paths under source to the same
// place under data, leaving files that exist there alone.
func migrateCopy(source, data string, paths []string) (copied, skipped int, err error) {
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
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return copied, skipped, err
		}
		var content []byte
		if legacy {
			text, err := os.ReadFile(path)
			if err != nil {
				return copied, skipped, err
			}
			names := []string{}
			for _, line := range splitLines(string(text)) {
				if name := strings.TrimSpace(line); name != "" {
					names = append(names, name)
				}
			}
			content, _ = json.Marshal(names)
		} else if content, err = os.ReadFile(path); err != nil {
			return copied, skipped, err
		}
		// Link a private staged copy into place, so a concurrent copy
		// never overwrites the target.
		stage := filepath.Join(filepath.Dir(target), ".migrate-"+UUID4Hex())
		if err := os.WriteFile(stage, content, 0o600); err != nil {
			return copied, skipped, err
		}
		err := os.Link(stage, target)
		os.Remove(stage)
		switch {
		case err == nil:
			copied++
		case os.IsExist(err):
			skipped++
		default:
			return copied, skipped, err
		}
	}
	return copied, skipped, nil
}

// splitLines splits s into lines at \n, \r\n or \r, without a trailing
// empty line.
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
	cl := newCommandLine("run", "", localDesc("run"))
	landing := cl.Bool("landing", false, "also supervise, run train and yield/cancel GitHub jobs")
	bind := cl.String("bind", "", "dashboard bind `address`")
	var port optionalInt
	cl.Var(&port, "port", "dashboard `port`")
	readOnly := cl.Bool("read-only", false, "serve the dashboard read-only")
	if _, err := cl.Parse(args); err != nil {
		return cl.Fail(err)
	}
	dashboard := []string{"dashboard"}
	if *bind != "" {
		dashboard = append(dashboard, "--bind", *bind)
	}
	if port.set {
		dashboard = append(dashboard, "--port", strconv.Itoa(port.n))
	}
	if *readOnly {
		dashboard = append(dashboard, "--read-only")
	}
	commands := [][]string{dashboard, {"collect"}, {"event-collect"}}
	if P.Cfg.Efficiency.Weekly {
		commands = append(commands, []string{"report", "--weekly"})
	}
	// The children have their own sessions: only this process hears the
	// terminal, so it must stop them however it is told to stop.
	ctx, stop := signal.NotifyContext(ctx, stopSignals()...)
	defer stop()
	if *landing {
		if err := assertOwner(ctx); err != nil {
			return fail(err)
		}
		commands[1] = append(commands[1], "--mutate")
		commands = append(commands, []string{"supervise"}, []string{"train", "run"})
	}
	release, err := lockFile(filepath.Join(P.Data, "locks", "stack.lock"), false)
	if err != nil {
		return fail(err)
	}
	defer release()
	type child struct {
		name string
		proc Process
		code int
		done chan struct{}
	}
	var lead *leader
	defer func() { // once the children have stopped
		if lead != nil {
			lead.release()
		}
	}()
	var children []*child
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
	if *landing {
		if lead, err = newLeader(); err == nil {
			err = lead.keep(ctx)
		}
		if err != nil {
			return fail(err)
		}
	}
	// This process alone holds the pipe's write end, so the children also see
	// it end when this process is killed.
	lifeline, held, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	defer lifeline.Close()
	defer held.Close()
	for _, command := range commands {
		if ctx.Err() != nil {
			return 0
		}
		argv := CLI(command...)
		argv = append([]string{argv[0], "--exit-with-stdin"}, argv[1:]...)
		proc, err := app.Runner.Start(context.WithoutCancel(ctx), &Cmd{Args: argv, Stdin: lifeline, Stdout: app.Stdout, Stderr: app.Stderr, NewSession: true})
		if err != nil {
			return fail(fmt.Errorf("%s: %w", command[0], err))
		}
		c := &child{name: command[0], proc: proc, done: make(chan struct{})}
		go func() { c.code, _ = proc.Wait(); close(c.done) }()
		children = append(children, c)
	}
	for {
		for _, c := range children {
			select {
			case <-c.done:
				return fail(fmt.Errorf("%s exited with status %d; stopping stack", c.name, c.code))
			default:
			}
		}
		if lead != nil {
			if err := lead.keep(ctx); err != nil {
				return fail(err)
			}
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(time.Second):
		}
	}
}

// stopSignals are the signals that stop `run`: an interrupt, SIGTERM and a
// hang-up, except those the process was started to ignore (nohup).
func stopSignals() []os.Signal {
	signals := []os.Signal{syscall.SIGTERM}
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			signals = append(signals, sig)
		}
	}
	return signals
}

// exitWithStdin stops this process when its standard input ends: like the
// parent does, SIGTERM to its process group, then SIGKILL.
func exitWithStdin(stdin io.Reader) {
	_, _ = io.Copy(io.Discard, stdin)
	signalOwnGroup(sigTERM)
	time.Sleep(execGroupGrace(app.Environ))
	signalOwnGroup(sigKILL)
}

func extraCommand(command string, args []string) int {
	switch command {
	case "capacity":
		for _, a := range args {
			if a == "--help" || a == "-h" {
				fmt.Fprintf(app.Stdout, "usage: pr-coord capacity [GATE-ARGS...]\n\n%s\n", localDesc(command))
				return 0
			}
		}
		for landingPaused() {
			app.Clock.Sleep(120 * time.Second)
		}
		capacity := P.Expand(P.Cfg.Landing.CICapacity, nil)
		if len(capacity) == 0 {
			return 0
		}
		code, err := runInherit(context.Background(), append(capacity, args...), CmdOpts{Dir: P.Checkout, Stdin: app.Stdin})
		if err != nil {
			return fail(err)
		}
		return code
	case "status":
		cl := newCommandLine(command, "", localDesc(command))
		if rest, err := cl.Parse(args); err != nil || len(rest) > 0 {
			if err == nil {
				err = usagef("unexpected arguments: %s", strings.Join(rest, " "))
			}
			return cl.Fail(err)
		}
		return fail(printStatus())
	case "host-back":
		cl := newCommandLine(command, "HOST", localDesc(command))
		rest, err := cl.Parse(args)
		if err == nil {
			err = wantArgs(rest, 1, 1, "HOST")
		}
		if err == nil {
			err = checkChoice("host", rest[0], P.HostKeys())
		}
		if err != nil {
			return cl.Fail(err)
		}
		host := rest[0]
		ssh := P.SSH(host)
		for len(ssh) > 0 && !P.Reachable(host) {
			app.Clock.Sleep(120 * time.Second)
		}
		fmt.Fprintf(app.Stdout, "%s is reachable\n", host)
	case "release-hold":
		cl := newCommandLine(command, "PR", localDesc(command))
		rest, err := cl.Parse(args)
		if err == nil {
			err = wantArgs(rest, 1, 1, "PR")
		}
		var pr int
		if err == nil {
			pr, err = positionalInt("PR", rest[0])
		}
		if err != nil {
			return cl.Fail(err)
		}
		for {
			var v struct {
				State string `json:"state"`
			}
			if err := ghJSON(context.Background(), &v, "pr", "view", strconv.Itoa(pr), "--json", "state"); err != nil {
				return fail(err)
			}
			if v.State == "MERGED" {
				break
			}
			app.Clock.Sleep(120 * time.Second)
		}
		if err := os.Remove(filepath.Join(P.Data, "locks/hold")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(err)
		}
		code, err := runInherit(context.Background(), CLI("log", fmt.Sprintf("#%d merged; released fast-track hold", pr)), CmdOpts{})
		if err != nil {
			return fail(err)
		}
		return code
	case "answer", "agent-questions":
		agent := command == "agent-questions"
		synopsis := "ID ANSWER..."
		if agent {
			synopsis = "[ID ANSWER...]"
		}
		cl := newCommandLine(command, synopsis, localDesc(command))
		rest, err := cl.Parse(args)
		if err == nil && !agent && len(rest) == 0 {
			err = usagef("missing question ID")
		}
		if err != nil {
			return cl.Fail(err)
		}
		if len(rest) == 0 {
			rows, err := state.LoadQuestions(questionsPath(true))
			if err != nil {
				return fail(err)
			}
			raw, err := state.Marshal(rows)
			if err != nil {
				return fail(err)
			}
			fmt.Fprintln(app.Stdout, indentJSON(raw))
			return 0
		}
		qid, answer := rest[0], rest[1:]
		if len(answer) == 0 {
			return cl.Fail(usagef("provide the answer"))
		}
		found := false
		update := func(rows []state.Question) ([]state.Question, bool) {
			for i := range rows {
				if rows[i].ID.String() == qid {
					rows[i].Answer = strings.Join(answer, " ")
					rows[i].AnsweredAt = Strftime("%Y-%m-%d %H:%M", app.Clock.Now())
					found = true
					return rows, true
				}
			}
			return rows, false
		}
		if !agent {
			if err := updateQuestions(false, update); err != nil || found {
				return fail(err)
			}
		}
		if err := updateQuestions(true, update); err != nil || found {
			return fail(err)
		}
		return fail(fmt.Errorf("unknown question %s", qid))
	}
	return 0
}

// printStatus prints the project, its hold and its state and train.
func printStatus() error {
	st, err := readRawJSONOrDefault(statePath(), `{"prs":[],"machines":[],"log":[]}`)
	if err != nil {
		return err
	}
	train, err := readRawJSONOrDefault(filepath.Join(P.Data, "train.json"), `[]`)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	b.Grow(len(st) + len(train) + 256)
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	err = enc.Encode(struct {
		Project string          `json:"project"`
		Repo    string          `json:"repo"`
		Config  string          `json:"config"`
		Data    string          `json:"data"`
		Hold    bool            `json:"hold"`
		State   json.RawMessage `json:"state"`
		Train   json.RawMessage `json:"train"`
	}{P.Name, P.Repo, P.ConfigFile, P.Data, landingPaused(), st, train})
	if err != nil {
		return err
	}
	_, err = app.Stdout.Write(b.Bytes())
	return err
}

// readRawJSONOrDefault reads a JSON file as validated RawMessage, returning
// fallback when the file does not exist.
func readRawJSONOrDefault(path, fallback string) (json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return json.RawMessage(fallback), nil
		}
		return nil, err
	}
	trimmed := bytes.TrimSpace(data)
	if !json.Valid(trimmed) {
		var v any
		if err := json.Unmarshal(trimmed, &v); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return json.RawMessage(trimmed), nil
}

// fail reports err (if any) as the command's failure: exit status 1.
func fail(err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintf(app.Stderr, "pr-coord: %v\n", err)
	return 1
}

// indentJSON indents compact JSON by one space per level.
func indentJSON(raw []byte) string {
	var b bytes.Buffer
	if err := json.Indent(&b, raw, "", " "); err != nil {
		return string(raw)
	}
	return b.String()
}

// Main runs the pr-coord command and exits the process.
func Main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Environ(), os.Stdin, os.Stdout, os.Stderr))
}

var (
	commandOrder []string
	commandHelp  map[string]string
)

func init() {
	commandOrder = make([]string, 0, len(moduleCommands)+len(localCommands)+len(stateCommands))
	commandHelp = make(map[string]string, len(moduleCommands)+len(localCommands)+len(stateCommands))
	for _, c := range moduleCommands {
		commandOrder = append(commandOrder, c.name)
		commandHelp[c.name] = c.desc
	}
	for _, c := range localCommands {
		commandOrder = append(commandOrder, c.name)
		commandHelp[c.name] = c.desc
	}
	for _, c := range stateCommands {
		commandOrder = append(commandOrder, c)
		commandHelp[c] = "read or update coordinator state"
	}
}

// runMain runs the command line and returns the process exit status.
func runMain(ctx context.Context, argv []string) (code int) {
	order := commandOrder
	help := commandHelp
	defer func() {
		// A panic is a bug: report it with its stack rather than crash
		// the caller (tests run commands in-process).
		if r := recover(); r != nil {
			fmt.Fprintf(app.Stderr, "pr-coord: internal error: %v\n%s", r, debug.Stack())
			code = 1
		}
	}()
	top := newCommandLine("", "COMMAND [ARGS...]", "Operate one configured pull request coordination project.")
	envProject := app.Getenv("PR_COORD_PROJECT")
	project := envProject
	if project == "" {
		project = "default"
	}
	top.StringVar(&project, "project", project, "project `name` (default $PR_COORD_PROJECT or \"default\")")
	configFile := top.String("config", "", "override project TOML `path`")
	dataDir := top.String("data-dir", "", "override project data `directory`")
	withStdin := top.Bool("exit-with-stdin", false, "stop when standard input ends (`run` starts its children with it)")
	showVersion := top.Bool("version", false, "print build version and exit")
	top.Usage = func() {
		top.printUsage()
		fmt.Fprintln(top.Output(), "\ncommands:")
		for _, n := range order {
			fmt.Fprintf(top.Output(), "  %-17s %s\n", n, help[n])
		}
	}
	top.SetOutput(app.Stderr)
	if err := top.FlagSet.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	projectFlagSet := false
	top.FlagSet.Visit(func(f *flag.Flag) {
		if f.Name == "project" {
			projectFlagSet = true
		}
	})
	if _, real := app.Runner.(ExecRunner); *withStdin && real {
		go exitWithStdin(app.Stdin)
	}
	if *showVersion || (top.NArg() > 0 && top.Arg(0) == "version") {
		fmt.Fprintln(app.Stdout, versionString())
		return 0
	}
	if top.NArg() == 0 {
		if app.Stdin == os.Stdin && app.Stdout == os.Stdout && tuiIsTTY(os.Stdin) && tuiIsTTY(os.Stdout) {
			return tuiLaunch(ctx, "tui", tuiLaunchOpts{
				Project:         project,
				ProjectExplicit: projectFlagSet || envProject != "",
				ConfigFile:      *configFile,
				DataDir:         *dataDir,
			}, nil)
		}
		top.SetOutput(app.Stdout)
		top.Usage()
		return 0
	}
	cmd, args := top.Arg(0), top.Args()[1:]
	if _, ok := help[cmd]; !ok {
		fmt.Fprintf(app.Stderr, "pr-coord: unknown command %q\n", cmd)
		top.Usage()
		return 2
	}
	if cmd == "tui" || cmd == "top" {
		return tuiLaunch(ctx, cmd, tuiLaunchOpts{
			Project:         project,
			ProjectExplicit: projectFlagSet || envProject != "",
			ConfigFile:      *configFile,
			DataDir:         *dataDir,
		}, args)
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
	p, err := NewProject(project, ProjectOpts{
		ConfigFile: *configFile, DataDir: *dataDir, Required: !helpOnly, ReadConfig: true,
	})
	if err != nil {
		fmt.Fprintf(app.Stderr, "pr-coord: %v\n", err)
		return 1
	}
	P = p
	if !helpOnly {
		if err := P.Prepare(); err != nil {
			fmt.Fprintf(app.Stderr, "pr-coord: %v\n", err)
			return 1
		}
		if cmd != "migrate" && cmd != "migrate-data" {
			if err := checkDataFormat(P.Name, P.Data); err != nil {
				fmt.Fprintf(app.Stderr, "pr-coord: %v\n", err)
				return 1
			}
		}
	}
	if _, ok := help[cmd]; ok && isModuleCommand(cmd) {
		if cmd == "cancel-stale" || cmd == "yield-runners" {
			if helpOnly {
				fmt.Fprintln(app.Stdout, help[cmd])
				return 0
			}
			if err := assertOwner(context.Background()); err != nil {
				return fail(err)
			}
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
	case "migrate-data":
		return migrateDataMain(args)
	case "run":
		return runStack(ctx, args)
	case "supervise", "collect", "handoff", "watch-draft", "finish-draft", "retry-reset", "prune", "remote-agent", "agent-env":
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
		return fail(fmt.Errorf("%s is not available in this build", cmd))
	}
	return fn(args)
}
