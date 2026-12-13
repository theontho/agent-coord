package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	if err := readJSON(path, &rows); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return rows, nil
}

// SaveTrain writes train.json atomically.
func SaveTrain(path string, rows []TrainEntry) error { return writeJSON(path, nonNil(rows)) }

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
	return Marshal([]any{r.At, r.Running, r.Waiting})
}

func (r *RunnerSample) UnmarshalJSON(b []byte) error {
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
