package prcoord

// The pause the loops take when GitHub limits the rate. gh does not pass on
// Retry-After, so the pause starts at githubPauseMin and doubles while the
// limit persists. Every process of the project shares it through
// locks/github-pause.

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	githubPauseMin = 5 * time.Minute
	githubPauseMax = 20 * time.Minute // a spent hourly quota is back within the hour
)

// githubPauseRecord is locks/github-pause: until when (Unix time) the loops
// leave GitHub alone, and for how many seconds that was.
type githubPauseRecord struct {
	Until   float64 `json:"until"`
	Seconds float64 `json:"seconds"`
}

func githubPausePath() string { return filepath.Join(P.Data, "locks", "github-pause") }

// githubLimited starts a pause after a rate-limited call. It is best effort:
// the call has failed either way.
func githubLimited() {
	if P == nil || P.Data == "" || githubPause() > 0 {
		return
	}
	release, err := lockFile(githubPausePath()+".lock", true)
	if err != nil {
		return
	}
	defer release()
	var last githubPauseRecord
	if readOptionalJSON(githubPausePath(), &last) != nil || githubPause() > 0 {
		return
	}
	now := UnixNow()
	length := githubPauseMin
	if now-last.Until < last.Seconds { // the limit outlasted the last pause
		length = min(2*seconds(last.Seconds), githubPauseMax)
	}
	if state.WriteJSON(githubPausePath(), githubPauseRecord{now + length.Seconds(), length.Seconds()}) == nil {
		fmt.Fprintf(app.Stderr, "pr-coord: GitHub limits the rate; the loops pause for %s\n", length)
	}
}

// githubPause is how much of the current pause is left.
func githubPause() time.Duration {
	var r githubPauseRecord
	if readOptionalJSON(githubPausePath(), &r) != nil {
		return 0
	}
	return min(max(0, seconds(r.Until-UnixNow())), githubPauseMax)
}
