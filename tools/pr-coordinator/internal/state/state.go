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
	"time"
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
	// ClosedAt is when prune first saw the PR merged or closed.
	ClosedAt string `json:"closed_at,omitempty"`
	Extra    Extra  `json:"-"`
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
	// LaunchHost is the host remote-agent started the agent on, at LaunchedAt;
	// the host collector last saw it running there at SeenAt (Unix times).
	LaunchHost string   `json:"launch_host,omitempty"`
	LaunchedAt *float64 `json:"launched_at,omitempty"`
	SeenAt     *float64 `json:"seen_at,omitempty"`
	Extra      Extra    `json:"-"`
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
		return appendJSONString(nil, m.Text), nil
	}
	return strconv.AppendInt(nil, int64(m.N), 10), nil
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
	if at, text, ok := parseLogEntryFast(b); ok {
		e.At, e.Text = at, text
		return nil
	}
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

func parseLogEntryFast(b []byte) (at, text string, ok bool) {
	s := bytes.TrimSpace(b)
	if len(s) < 7 || s[0] != '[' || s[len(s)-1] != ']' {
		return "", "", false
	}
	i := 1
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	if i >= len(s) || s[i] != '"' {
		return "", "", false
	}
	i++
	aStart := i
	for i < len(s) && s[i] != '"' {
		if s[i] == '\\' || s[i] < 0x20 {
			return "", "", false
		}
		i++
	}
	if i >= len(s) {
		return "", "", false
	}
	aEnd := i
	i++
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	if i >= len(s) || s[i] != ',' {
		return "", "", false
	}
	i++
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	if i >= len(s) || s[i] != '"' {
		return "", "", false
	}
	i++
	tStart := i
	for i < len(s) && s[i] != '"' {
		if s[i] == '\\' || s[i] < 0x20 {
			return "", "", false
		}
		i++
	}
	if i >= len(s) {
		return "", "", false
	}
	tEnd := i
	i++
	for i < len(s)-1 && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	if i != len(s)-1 {
		return "", "", false
	}
	return string(s[aStart:aEnd]), string(s[tStart:tEnd]), true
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
func appendOptStringField(dst []byte, key, val string) []byte {
	if val == "" {
		return dst
	}
	dst = append(dst, ',')
	dst = append(dst, key...)
	return appendJSONString(dst, val)
}

func (p *PR) UnmarshalJSON(b []byte) error { return decodeKeep(b, (*plainPR)(p), &p.Extra) }
func (p PR) MarshalJSON() ([]byte, error) {
	if len(p.Extra) > 0 || p.ClosedAt != "" {
		return encodeKeep(plainPR(p), p.Extra)
	}
	dst := make([]byte, 0, 64+len(p.Title)+len(p.Stage)+len(p.Machine)+len(p.Note))
	dst = append(dst, `{"number":`...)
	dst = strconv.AppendInt(dst, int64(p.Number), 10)
	dst = appendOptStringField(dst, `"title":`, p.Title)
	dst = appendOptStringField(dst, `"stage":`, p.Stage)
	dst = appendOptStringField(dst, `"machine":`, p.Machine)
	dst = appendOptStringField(dst, `"note":`, p.Note)
	return append(dst, '}'), nil
}
func (m *Machine) UnmarshalJSON(b []byte) error { return decodeKeep(b, (*plainMachine)(m), &m.Extra) }
func (m Machine) MarshalJSON() ([]byte, error) {
	if len(m.Extra) > 0 {
		return encodeKeep(plainMachine(m), m.Extra)
	}
	dst := make([]byte, 0, 48+len(m.Name)+len(m.OS)+len(m.Status)+len(m.Task))
	dst = append(dst, `{"name":`...)
	dst = appendJSONString(dst, m.Name)
	dst = append(dst, `,"os":`...)
	dst = appendJSONString(dst, m.OS)
	dst = append(dst, `,"status":`...)
	dst = appendJSONString(dst, m.Status)
	dst = append(dst, `,"task":`...)
	dst = appendJSONString(dst, m.Task)
	return append(dst, '}'), nil
}
func (c *Cert) UnmarshalJSON(b []byte) error { return decodeKeep(b, (*plainCert)(c), &c.Extra) }
func (c Cert) MarshalJSON() ([]byte, error) {
	if len(c.Extra) > 0 {
		return encodeKeep(plainCert(c), c.Extra)
	}
	dst := make([]byte, 0, 80+len(c.Target)+len(c.Status)+len(c.SHA)+len(c.Host)+len(c.At))
	dst = append(dst, `{"pr":`...)
	dst = strconv.AppendInt(dst, int64(c.PR), 10)
	dst = appendOptStringField(dst, `"target":`, c.Target)
	dst = appendOptStringField(dst, `"status":`, c.Status)
	dst = appendOptStringField(dst, `"sha":`, c.SHA)
	dst = appendOptStringField(dst, `"host":`, c.Host)
	dst = appendOptStringField(dst, `"at":`, c.At)
	if !c.PID.IsZero() {
		dst = append(dst, `,"pid":`...)
		if c.PID.number {
			dst = append(dst, c.PID.text...)
		} else {
			dst = appendJSONString(dst, c.PID.text)
		}
	}
	return append(dst, '}'), nil
}
func (a *Agent) UnmarshalJSON(b []byte) error { return decodeKeep(b, (*plainAgent)(a), &a.Extra) }
func (a Agent) MarshalJSON() ([]byte, error) {
	if len(a.Extra) > 0 || a.LaunchHost != "" || a.LaunchedAt != nil || a.SeenAt != nil {
		return encodeKeep(plainAgent(a), a.Extra)
	}
	dst := make([]byte, 0, 80+len(a.Name)+len(a.Status)+len(a.Started)+len(a.At)+len(a.PR)+len(a.Task)+len(a.Machine))
	dst = append(dst, `{"name":`...)
	dst = appendJSONString(dst, a.Name)
	dst = appendOptStringField(dst, `"status":`, a.Status)
	dst = appendOptStringField(dst, `"started":`, a.Started)
	dst = appendOptStringField(dst, `"at":`, a.At)
	dst = appendOptStringField(dst, `"pr":`, a.PR)
	dst = appendOptStringField(dst, `"task":`, a.Task)
	dst = appendOptStringField(dst, `"machine":`, a.Machine)
	return append(dst, '}'), nil
}
func (r *Run) UnmarshalJSON(b []byte) error { return decodeKeep(b, (*plainRun)(r), &r.Extra) }
func (r Run) MarshalJSON() ([]byte, error) {
	if len(r.Extra) > 0 {
		return encodeKeep(plainRun(r), r.Extra)
	}
	dst := make([]byte, 0, 80+len(r.ID)+len(r.Status)+len(r.Started)+len(r.At)+len(r.Host)+len(r.Cmd)+len(r.Label))
	dst = append(dst, `{"id":`...)
	dst = appendJSONString(dst, r.ID)
	dst = appendOptStringField(dst, `"status":`, r.Status)
	dst = appendOptStringField(dst, `"started":`, r.Started)
	dst = appendOptStringField(dst, `"at":`, r.At)
	dst = appendOptStringField(dst, `"host":`, r.Host)
	dst = appendOptStringField(dst, `"cmd":`, r.Cmd)
	dst = appendOptStringField(dst, `"label":`, r.Label)
	return append(dst, '}'), nil
}
func (h *Host) UnmarshalJSON(b []byte) error  { return decodeKeep(b, (*plainHost)(h), &h.Extra) }
func (h Host) MarshalJSON() ([]byte, error)   { return encodeKeep(plainHost(h), h.Extra) }
func (l *Lease) UnmarshalJSON(b []byte) error { return decodeKeep(b, (*plainLease)(l), &l.Extra) }
func (l Lease) MarshalJSON() ([]byte, error)  { return encodeKeep(plainLease(l), l.Extra) }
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
	pe := indentMarshalPool.Get().(*pooledEncoder)
	pe.buf.Reset()
	if err := pe.enc.Encode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	err := WriteFileAtomic(path, bytes.TrimSuffix(pe.buf.Bytes(), []byte("\n")))
	putPooledEncoder(&indentMarshalPool, pe)
	return err
}

func writeFileAtomic(path string, data []byte, perm os.FileMode, syncFile bool) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(perm); err != nil && runtime.GOOS != "windows" {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if syncFile {
		if err := f.Sync(); err != nil {
			f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	return renameAtomic(tmp, path)
}

var renameRetrySleep = time.Sleep

func renameWithRetry(tmp, path string, renameFn func(string, string) error, isRetryable func(error) bool) error {
	const maxAttempts = 16
	delay := time.Millisecond
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err = renameFn(tmp, path)
		if err == nil || !isRetryable(err) || attempt == maxAttempts-1 {
			return err
		}
		renameRetrySleep(delay)
		delay = min(delay*2, 50*time.Millisecond)
	}
	return err
}

// WriteFileAtomic replaces path with data through a synced temporary file
// in the same directory and a rename, keeping the file's permissions;
// readers see the old or the new file.
func WriteFileAtomic(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	return writeFileAtomic(path, data, mode, true)
}

// WriteFileAtomicNoSync replaces path with data through a temporary file in
// the same directory and an atomic rename, omitting fsync. Use only for
// immutable, re-fetchable cache entries where losing a recent write on sudden
// power loss is harmless and simply causes a re-fetch.
func WriteFileAtomicNoSync(path string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o644
	}
	return writeFileAtomic(path, data, perm, false)
}
