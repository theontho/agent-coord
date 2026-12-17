package prcoord

// The landing lease: the commit message at refs/coord/leader/BASE in the
// repository names the coordinator that may run with --landing for that base
// branch, and until when. The locks under DATA cover one machine only. Each update is a
// compare-and-swap push, so one of two racing coordinators loses. Older
// versions ignore the ref. A lease that cannot be read or written (offline, a
// rule against the ref) is reported and does not stop landing.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const (
	leaderLease = 15 * time.Minute
	leaderRenew = 5 * time.Minute
	// leaderTree is the empty tree.
	leaderTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

func leaderRef() string { return "refs/coord/leader/" + P.Base }

// leaderRecord is the lease's commit message.
type leaderRecord struct {
	Holder  string  `json:"holder"`
	Expires float64 `json:"expires"` // Unix time
}

// leaderHeldError reports another coordinator's live lease.
type leaderHeldError struct{ rec leaderRecord }

func (e *leaderHeldError) Error() string {
	left := time.Duration(max(0, e.rec.Expires-UnixNow()) * float64(time.Second))
	return fmt.Sprintf("another coordinator (%s) is landing for this repository and base branch; stop it, or wait %s if it is gone (%s)",
		e.rec.Holder, left.Round(time.Second), leaderRef())
}

// leader is this coordinator's side of the lease.
type leader struct {
	holder string
	oid    string  // the lease commit it pushed last
	next   float64 // when to renew (Unix time)
	warned string
}

// newLeader names the holder by a hash, as the repository may be public: of
// the host name and a random ID in DATA, so that neither a restart nor a copy
// of DATA on another machine is mistaken.
func newLeader() (*leader, error) {
	path := filepath.Join(P.Data, "locks", "leader-id")
	id, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		id = []byte(UUID4Hex())
		err = state.WriteFileAtomic(path, id)
	}
	if err != nil {
		return nil, err
	}
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(string(id) + "\n" + host))
	return &leader{holder: fmt.Sprintf("%x", sum[:6])}, nil
}

func leaderGit(ctx context.Context, args ...string) (string, error) {
	r, err := runCaptureIn(ctx, append([]string{"git"}, args...), CmdOpts{Dir: P.Checkout, Timeout: 30 * time.Second})
	if err != nil {
		return "", err
	}
	if r.Code != 0 {
		return "", fmt.Errorf("git %s failed: %s", args[0], runeSuffix(strings.TrimSpace(r.Stderr), 300))
	}
	return strings.TrimSpace(r.Stdout), nil
}

// leaderRead returns the lease commit in the repository ("" for none) and
// its record. A record that does not parse counts as expired.
func leaderRead(ctx context.Context) (oid string, rec leaderRecord, err error) {
	listed, err := leaderGit(ctx, "ls-remote", P.Remote, leaderRef())
	if err != nil || listed == "" {
		return "", rec, err
	}
	if _, err := leaderGit(ctx, "fetch", "-q", "--no-tags", P.Remote, "+"+leaderRef()+":"+leaderRef()); err != nil {
		return "", rec, err
	}
	if oid, err = leaderGit(ctx, "rev-parse", leaderRef()); err != nil {
		return "", rec, err
	}
	text, err := leaderGit(ctx, "show", "-s", "--format=%B", oid)
	if err != nil {
		return "", rec, err
	}
	if json.Unmarshal([]byte(text), &rec) != nil {
		rec = leaderRecord{}
	}
	return oid, rec, nil
}

// acquire takes or renews the lease; a *leaderHeldError means that another
// coordinator has it.
func (l *leader) acquire(ctx context.Context) error {
	for try := 0; ; try++ {
		old, rec, err := leaderRead(ctx)
		if err != nil {
			return err
		}
		if rec.Holder != l.holder && rec.Expires > UnixNow() {
			return &leaderHeldError{rec}
		}
		text, err := json.Marshal(leaderRecord{l.holder, UnixNow() + leaderLease.Seconds()})
		if err != nil {
			return err
		}
		oid, err := leaderGit(ctx, "-c", "user.name=pr-coord", "-c", "user.email=pr-coord@localhost",
			"commit-tree", leaderTree, "-m", string(text))
		if err != nil {
			return err
		}
		if err = leaderPush(ctx, old, oid); err == nil {
			l.oid = oid
			return nil
		}
		// Another coordinator may have been first: look again, once.
		if try > 0 || ctx.Err() != nil {
			return err
		}
	}
}

// leaderPush moves the ref from old ("" for none) to oid ("" deletes it).
func leaderPush(ctx context.Context, old, oid string) error {
	_, err := leaderGit(ctx, "push", "-q", "--no-verify", "--force-with-lease="+leaderRef()+":"+old, P.Remote, oid+":"+leaderRef())
	return err
}

// keep renews the lease when it is due. It fails only when another
// coordinator has the lease.
func (l *leader) keep(ctx context.Context) error {
	if UnixNow() < l.next {
		return nil
	}
	err := l.acquire(ctx)
	l.next = UnixNow() + leaderRenew.Seconds()
	var held *leaderHeldError
	if errors.As(err, &held) {
		return err
	}
	text := ""
	if err != nil && ctx.Err() == nil {
		text = err.Error()
		if text != l.warned {
			fmt.Fprintf(app.Stderr, "pr-coord: landing without the repository's lease, which only guards against a second coordinator: %s\n", text)
		}
	}
	l.warned = text
	return nil
}

// release ends the lease so that another machine can land at once.
func (l *leader) release() {
	if l.oid == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = leaderPush(ctx, l.oid, "") // it expires otherwise
}
