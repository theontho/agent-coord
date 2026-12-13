// Package state models the coordinator's shared data files: the dashboard
// state (DATA/state.json) and the question queues (DATA/questions.json for
// the owner, DATA/agent_questions.json for the coordinator).
//
// Every object keeps the keys its type does not model (Extra), so a
// command that rewrites a file keeps what other commands wrote there.
// Load and Save do no locking; callers hold the file's lock around a
// read-modify-write.
package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
)

// State is state.json, the coordinator dashboard's state.
type State struct {
	Updated  string     `json:"updated,omitempty"`
	Headline string     `json:"headline,omitempty"`
	PRs      []PR       `json:"prs"`
	Machines []Machine  `json:"machines"`
	Log      []LogEntry `json:"log"`
	Certs    []Cert     `json:"certs,omitempty"`
	Agents   []Agent    `json:"agents,omitempty"`
	Runs     []Run      `json:"runs,omitempty"`

	// Hosts is the latest probe of each configured host, by host key.
	Hosts           map[string]*Host `json:"hosts,omitempty"`
	HostsAt         string           `json:"hosts_at,omitempty"`
	HostsObservedAt *float64         `json:"hosts_observed_at,omitempty"` // Unix time of the probe
	ControllerLocks []string         `json:"controller_locks,omitempty"`
	// HostIdle holds the idle episode of each host without work.
	HostIdle map[string]*IdleEpisode `json:"host_idle,omitempty"`

	// Graph is the PR dependency graph, replaced whole by `pr-coord graph`.
	Graph json.RawMessage `json:"graph,omitempty"`

	// Runners is the hosted runners' latest usage and RunnerHistory its
	// recent totals, both written by yield-runners.
	Runners       *RunnerUsage   `json:"runners,omitempty"`
	RunnerHistory []RunnerSample `json:"runner_history,omitempty"`

	Extra Extra `json:"-"`
}

// PR is a tracked pull request on the dashboard.
type PR struct {
	Number  int    `json:"number"`
	Title   string `json:"title,omitempty"`
	Stage   string `json:"stage,omitempty"`
	Machine string `json:"machine,omitempty"`
	Note    string `json:"note,omitempty"`
	Extra   Extra  `json:"-"`
}

// Machine is a host card on the dashboard, derived from the hosts' probes
// and recorded work.
type Machine struct {
	Name   string `json:"name"`
	OS     string `json:"os"`
	Status string `json:"status"`
	Task   string `json:"task"`
	Extra  Extra  `json:"-"`
}

// Cert is a certification job's latest record.
type Cert struct {
	PR     int    `json:"pr"`
	Target string `json:"target,omitempty"`
	Status string `json:"status,omitempty"`
	SHA    string `json:"sha,omitempty"`
	Host   string `json:"host,omitempty"`
	At     string `json:"at,omitempty"`
	PID    ID     `json:"pid,omitzero"`
	Extra  Extra  `json:"-"`
}

// Agent is an implementer or helper agent's latest report.
type Agent struct {
	Name    string `json:"name"`
	Status  string `json:"status,omitempty"`
	Started string `json:"started,omitempty"`
	At      string `json:"at,omitempty"`
	PR      string `json:"pr,omitempty"`
	Task    string `json:"task,omitempty"`
	Machine string `json:"machine,omitempty"`
	Extra   Extra  `json:"-"`
}

// Run is a remote test run's latest record.
type Run struct {
	ID      string `json:"id"`
	Status  string `json:"status,omitempty"`
	Started string `json:"started,omitempty"`
	At      string `json:"at,omitempty"`
	Host    string `json:"host,omitempty"`
	Cmd     string `json:"cmd,omitempty"`
	Label   string `json:"label,omitempty"`
	Extra   Extra  `json:"-"`
}

// Host is one probe of a host's live work.
type Host struct {
	Reachable bool `json:"reachable"`
	// ActivityKnown is false when only reachability is known (a process
	// probe stood in for an unreachable agent-coord); unset means true.
	ActivityKnown *bool    `json:"activity_known,omitempty"`
	Leases        []Lease  `json:"leases,omitempty"`
	Locks         []string `json:"locks,omitempty"`
	Summary       string   `json:"summary,omitempty"`
	Extra         Extra    `json:"-"`
}

// Activity reports whether the probe saw the host's work, not only that
// it answered.
func (h *Host) Activity() bool { return h.ActivityKnown == nil || *h.ActivityKnown }

// Lease is an agent-coord lease, queued request or heavy process on a host.
type Lease struct {
	ID         string   `json:"id,omitempty"`
	State      string   `json:"state"` // held, waiting or running (a process)
	Cores      float64  `json:"cores"`
	Mem        string   `json:"mem,omitempty"`
	Minutes    Minutes  `json:"minutes"`
	Label      string   `json:"label"`
	Unit       string   `json:"unit,omitempty"`
	Detached   bool     `json:"detached,omitempty"`
	Restarting bool     `json:"restarting,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	Extra      Extra    `json:"-"`
}

// Minutes is a lease's age: whole minutes from agent-coord, or the elapsed
// time a process probe printed (Text).
type Minutes struct {
	N    int
	Text string
}

func (m Minutes) String() string {
	if m.Text != "" {
		return m.Text
	}
	return strconv.Itoa(m.N)
}

func (m Minutes) MarshalJSON() ([]byte, error) {
	if m.Text != "" {
		return Marshal(m.Text)
	}
	return Marshal(m.N)
}

func (m *Minutes) UnmarshalJSON(b []byte) error {
	*m = Minutes{}
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &m.Text)
	}
	if string(b) == "null" {
		return nil
	}
	var f float64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	m.N = int(f)
	return nil
}

// IdleEpisode is a host's current stretch without work. Since is unset
// while the episode has not (re)started: the host was busy, unreachable or
// not probed in time.
type IdleEpisode struct {
	Since *float64 `json:"since,omitempty"` // Unix time
	ID    string   `json:"id,omitempty"`
	Extra Extra    `json:"-"`
}

// LogEntry is a coordinator log line: [date, message].
type LogEntry struct {
	At   string
	Text string
}

func (e LogEntry) MarshalJSON() ([]byte, error) {
	dst := make([]byte, 0, len(e.At)+len(e.Text)+7)
	dst = append(dst, '[')
	dst = appendJSONString(dst, e.At)
	dst = append(dst, ',')
	dst = appendJSONString(dst, e.Text)
	dst = append(dst, ']')
	return dst, nil
}

func (e *LogEntry) UnmarshalJSON(b []byte) error {
	var pair []string
	if err := json.Unmarshal(b, &pair); err != nil {
		return err
	}
	if len(pair) != 2 {
		return fmt.Errorf("log entry has %d items, want [date, message]", len(pair))
	}
	e.At, e.Text = pair[0], pair[1]
	return nil
}

// The plain types decode and encode the modelled keys; the methods below
// add Extra.

type (
	plainState   State
	plainPR      PR
	plainMachine Machine
	plainCert    Cert
	plainAgent   Agent
	plainRun     Run
	plainHost    Host
	plainLease   Lease
	plainIdle    IdleEpisode
)

func (s *State) UnmarshalJSON(b []byte) error { return decodeKeep(b, (*plainState)(s), &s.Extra) }
func (s State) MarshalJSON() ([]byte, error) {
	// The dashboard expects these lists even when empty.
	s.PRs = nonNil(s.PRs)
	s.Machines = nonNil(s.Machines)
	s.Log = nonNil(s.Log)
	return encodeKeep(plainState(s), s.Extra)
}
func (p *PR) UnmarshalJSON(b []byte) error      { return decodeKeep(b, (*plainPR)(p), &p.Extra) }
func (p PR) MarshalJSON() ([]byte, error)       { return encodeKeep(plainPR(p), p.Extra) }
func (m *Machine) UnmarshalJSON(b []byte) error { return decodeKeep(b, (*plainMachine)(m), &m.Extra) }
func (m Machine) MarshalJSON() ([]byte, error)  { return encodeKeep(plainMachine(m), m.Extra) }
func (c *Cert) UnmarshalJSON(b []byte) error    { return decodeKeep(b, (*plainCert)(c), &c.Extra) }
func (c Cert) MarshalJSON() ([]byte, error)     { return encodeKeep(plainCert(c), c.Extra) }
func (a *Agent) UnmarshalJSON(b []byte) error   { return decodeKeep(b, (*plainAgent)(a), &a.Extra) }
func (a Agent) MarshalJSON() ([]byte, error)    { return encodeKeep(plainAgent(a), a.Extra) }
func (r *Run) UnmarshalJSON(b []byte) error     { return decodeKeep(b, (*plainRun)(r), &r.Extra) }
func (r Run) MarshalJSON() ([]byte, error)      { return encodeKeep(plainRun(r), r.Extra) }
func (h *Host) UnmarshalJSON(b []byte) error    { return decodeKeep(b, (*plainHost)(h), &h.Extra) }
func (h Host) MarshalJSON() ([]byte, error)     { return encodeKeep(plainHost(h), h.Extra) }
func (l *Lease) UnmarshalJSON(b []byte) error   { return decodeKeep(b, (*plainLease)(l), &l.Extra) }
func (l Lease) MarshalJSON() ([]byte, error)    { return encodeKeep(plainLease(l), l.Extra) }
func (e *IdleEpisode) UnmarshalJSON(b []byte) error {
	return decodeKeep(b, (*plainIdle)(e), &e.Extra)
}
func (e IdleEpisode) MarshalJSON() ([]byte, error) { return encodeKeep(plainIdle(e), e.Extra) }

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// Load reads a state file; a missing file is an empty state.
func Load(path string) (*State, error) {
	s := &State{}
	if err := ReadJSON(path, s); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return s, nil
}

// Save writes a state file atomically.
func Save(path string, s *State) error { return WriteJSON(path, s) }

// ReadJSON decodes the JSON file at path into v; a missing file is
// reported with fs.ErrNotExist.
func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// WriteJSON writes v to path as JSON indented by one space, through a
// temporary file and rename.
func WriteJSON(path string, v any) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return WriteFileAtomic(path, bytes.TrimSuffix(b.Bytes(), []byte("\n")))
}

// WriteFileAtomic replaces path with data through a synced temporary file
// in the same directory and a rename, keeping the file's permissions;
// readers see the old or the new file.
func WriteFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := f.Chmod(mode); err != nil && runtime.GOOS != "windows" {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
