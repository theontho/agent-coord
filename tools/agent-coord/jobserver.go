package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// run --jobserver: the run client is the GNU make jobserver for its lease,
// so nested make, cargo and ninja share its cores instead of each starting
// N jobs. The client makes a FIFO in a private directory, writes N-1 tokens
// (the command holds the implicit Nth) and exports MAKEFLAGS (and
// CARGO_MAKEFLAGS) with --jobserver-auth=fifo:PATH, which make >= 4.4,
// cargo and ninja >= 1.13 understand. Older makes ignore the option and
// keep the -jN beside it. The FIFO goes when the lease ends: the client
// removes it, and inside the private TMPDIR the service removes it too if
// the client is killed. Unix only (jobserver_unix.go); a no-op on Windows.

// JobserverDirName is the FIFO's directory inside the private TMPDIR.
const JobserverDirName = ".agent-coord-jobserver"

// jobserverPoll is how often a shrinking jobserver reads back returned
// tokens, and how often it checks the lease file for a new grant.
var jobserverPoll = 200 * time.Millisecond

// jobserverTokens is the tokens in circulation for a lease of cores: one
// fewer than the whole cores (at least 1), as make's own jobserver does.
func jobserverTokens(cores float64) int { return max(int(cores), 1) - 1 }

// jobserverMakeflags is MAKEFLAGS with this jobserver in place of any
// earlier -j/--jobs and jobserver options (an enclosing make's), keeping
// every other flag and the command-line variables after " -- ".
func jobserverMakeflags(existing string, jobs int, fifo string) string {
	words := strings.Fields(existing)
	var flags, vars []string
	for i, w := range words {
		if w == "--" {
			vars = words[i:]
			break
		}
		switch {
		case i == 0 && !strings.HasPrefix(w, "-") && !strings.Contains(w, "="):
			// make's leading word of single-letter flags ("ks"): drop a bare j.
			if w = strings.ReplaceAll(w, "j", ""); w != "" {
				flags = append(flags, w)
			}
		case strings.HasPrefix(w, "-j"), w == "--jobs", strings.HasPrefix(w, "--jobs="),
			strings.HasPrefix(w, "--jobserver-auth="), strings.HasPrefix(w, "--jobserver-fds="),
			strings.HasPrefix(w, "--jobserver-style="):
		default:
			flags = append(flags, w)
		}
	}
	ours := []string{"-j" + strconv.Itoa(max(jobs, 1)), "--jobserver-auth=fifo:" + fifo}
	if len(flags) > 0 && !strings.HasPrefix(flags[0], "-") {
		ours = append([]string{flags[0]}, append(ours, flags[1:]...)...)
	} else {
		ours = append(ours, flags...)
	}
	return strings.Join(append(ours, vars...), " ")
}

// jobserverEnv adds the jobserver to env for a lease of cores.
func jobserverEnv(env []string, cores float64, fifo string) []string {
	jobs := max(int(cores), 1)
	env = setEnv(env, "MAKEFLAGS", jobserverMakeflags(getEnv(env, "MAKEFLAGS"), jobs, fifo))
	env = setEnv(env, "CARGO_MAKEFLAGS", jobserverMakeflags(getEnv(env, "CARGO_MAKEFLAGS"), jobs, fifo))
	return env
}

// jobserverAccount keeps the token count: circulating tokens are in the
// FIFO or held by clients; owed are those still to withhold after a shrink.
type jobserverAccount struct {
	circulating, owed int
}

// resize sets the target to tokens: returns how many to write now (growth
// first cancels what is still owed).
func (a *jobserverAccount) resize(tokens int) (write int) {
	delta := tokens - (a.circulating - a.owed)
	if delta > 0 {
		cancel := min(delta, a.owed)
		a.owed -= cancel
		delta -= cancel
		a.circulating += delta
		return delta
	}
	a.owed += -delta
	return 0
}

// withheld records n tokens read back and kept.
func (a *jobserverAccount) withheld(n int) {
	a.circulating -= n
	a.owed -= n
}

// leaseFileCores is line 1 of a lease file: the cores to use now.
func leaseFileCores(path string) (float64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	line, _, _ := strings.Cut(string(data), "\n")
	cores, err := strconv.ParseFloat(strings.TrimSpace(line), 64)
	return cores, err == nil && cores > 0
}

// jobserverDir is where the FIFO goes: inside the private TMPDIR when there
// is one (the service removes it with the lease, even if this client is
// killed), else a new directory in the usual temp directory.
func jobserverDir(privateTmp string) (string, error) {
	if privateTmp != "" {
		dir := privateTmp + string(os.PathSeparator) + JobserverDirName
		if err := os.Mkdir(dir, 0o700); err == nil {
			return dir, nil
		}
	}
	return os.MkdirTemp("", "agent-coord-jobserver-")
}

func jobserverNote(leaseID string, err error) {
	errln("agent-coord: %s: no jobserver (%s); nested builds use their own -j", leaseID, fmt.Sprint(err))
}

// startJobserverFn is startJobserver, replaceable in tests.
var startJobserverFn = startJobserver
