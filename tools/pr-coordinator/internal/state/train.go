package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
)

// TrainEntry is a row of train.json, the landing train's queue: a PR
// handed to the train at a head, the worktree the train refreshes it in,
// and the train's progress with it.
type TrainEntry struct {
	PR int `json:"pr"`
	// Head is the handed-off head; unset in rows that predate it.
	Head     string `json:"head,omitempty"`
	Worktree string `json:"worktree"`
	Stage    string `json:"stage,omitempty"`
	Added    string `json:"added,omitempty"`
	// Token identifies one registration: a new registration of the PR
	// withdraws the previous one's worker.
	Token string `json:"token,omitempty"`
	Note  string `json:"note,omitempty"`
	At    string `json:"at,omitempty"`
	Extra Extra  `json:"-"`
}

// Ticket identifies the registration: its token, or when it was added for
// rows that predate tokens.
func (e *TrainEntry) Ticket() string {
	if e.Token != "" {
		return e.Token
	}
	return e.Added
}

type plainTrainEntry TrainEntry

func (e *TrainEntry) UnmarshalJSON(b []byte) error {
	return decodeKeep(b, (*plainTrainEntry)(e), &e.Extra)
}
func (e TrainEntry) MarshalJSON() ([]byte, error) { return encodeKeep(plainTrainEntry(e), e.Extra) }

// LoadTrain reads train.json; a missing file is an empty queue.
func LoadTrain(path string) ([]TrainEntry, error) {
	var rows []TrainEntry
	if err := ReadJSON(path, &rows); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return rows, nil
}

// SaveTrain writes train.json atomically.
func SaveTrain(path string, rows []TrainEntry) error { return WriteJSON(path, nonNil(rows)) }

// RunnerUsage is the hosted runners' latest usage, by operating system and
// by kind of run, as yield-runners records it for the dashboard.
type RunnerUsage struct {
	Running       map[string]float64 `json:"running"`
	Waiting       map[string]float64 `json:"waiting"`
	ByKind        map[string]float64 `json:"by_kind"`
	OldestWaitMin map[string]float64 `json:"oldest_wait_min"`
	At            string             `json:"at"`
	Extra         Extra              `json:"-"`
}

type plainRunnerUsage RunnerUsage

func (u *RunnerUsage) UnmarshalJSON(b []byte) error {
	return decodeKeep(b, (*plainRunnerUsage)(u), &u.Extra)
}

// MarshalJSON writes every count, empty ones as {}.
func (u RunnerUsage) MarshalJSON() ([]byte, error) {
	for _, m := range []*map[string]float64{&u.Running, &u.Waiting, &u.ByKind, &u.OldestWaitMin} {
		if *m == nil {
			*m = map[string]float64{}
		}
	}
	return encodeKeep(plainRunnerUsage(u), u.Extra)
}

// RunnerSample is a runner_history point: [at, running, waiting].
type RunnerSample struct {
	At               string
	Running, Waiting float64
}

func (r RunnerSample) MarshalJSON() ([]byte, error) {
	dst := make([]byte, 0, len(r.At)+24)
	dst = append(dst, '[')
	dst = appendJSONString(dst, r.At)
	dst = append(dst, ',')
	dst = appendJSONFloat(dst, r.Running)
	dst = append(dst, ',')
	dst = appendJSONFloat(dst, r.Waiting)
	dst = append(dst, ']')
	return dst, nil
}

func (r *RunnerSample) UnmarshalJSON(b []byte) error {
	// Fast path for the standard [string, number, number] form.
	if at, run, wait, ok := parseRunnerSampleFast(b); ok {
		r.At, r.Running, r.Waiting = at, run, wait
		return nil
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if len(raw) != 3 {
		return fmt.Errorf("runner history point has %d items, want [at, running, waiting]", len(raw))
	}
	if err := json.Unmarshal(raw[0], &r.At); err != nil {
		return err
	}
	if err := json.Unmarshal(raw[1], &r.Running); err != nil {
		return err
	}
	return json.Unmarshal(raw[2], &r.Waiting)
}

func parseRunnerSampleFast(b []byte) (at string, running, waiting float64, ok bool) {
	s := bytes.TrimSpace(b)
	if len(s) < 7 || s[0] != '[' || s[len(s)-1] != ']' {
		return "", 0, 0, false
	}
	i := 1
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	if i >= len(s) || s[i] != '"' {
		return "", 0, 0, false
	}
	i++
	start := i
	for i < len(s) && s[i] != '"' {
		if s[i] == '\\' || s[i] < 0x20 {
			return "", 0, 0, false
		}
		i++
	}
	if i >= len(s) {
		return "", 0, 0, false
	}
	atBytes := s[start:i]
	i++
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	if i >= len(s) || s[i] != ',' {
		return "", 0, 0, false
	}
	i++
	rest := s[i : len(s)-1]
	comma := bytes.IndexByte(rest, ',')
	if comma < 0 || bytes.IndexByte(rest[comma+1:], ',') >= 0 {
		return "", 0, 0, false
	}
	v1, err1 := strconv.ParseFloat(string(bytes.TrimSpace(rest[:comma])), 64)
	v2, err2 := strconv.ParseFloat(string(bytes.TrimSpace(rest[comma+1:])), 64)
	if err1 != nil || err2 != nil {
		return "", 0, 0, false
	}
	return string(atBytes), v1, v2, true
}
