package prcoord

// Reconcile stopped certification jobs with GitHub's published status.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/state"
)

const reconcileConcurrency = 8

func init() { registerCommand("reconcile", reconcileMain) }

// certProcess returns pid if it is a live pr-coord cert/cert-pr process
// for this project (or, with legacy, a cert.sh), or 0.
func certProcess(pid int, legacy bool) int {
	if pid < 2 {
		return 0
	}
	out, ok := processCommandLine(context.Background(), pid)
	if !ok {
		return 0
	}
	if strings.Contains(out, "pr-coord") &&
		(strings.Contains(out, " cert ") || strings.Contains(out, " cert-pr ")) &&
		(strings.Contains(out, P.ConfigFile) || strings.Contains(out, "--project "+P.Name+" ")) {
		return pid
	}
	if legacy && strings.Contains(out, "cert.sh ") {
		return pid
	}
	return 0
}

// certStatus is a GitHub commit status.
type certStatus struct {
	Context string `json:"context"`
	State   string `json:"state"`
}

func reconcileMain(args []string) int {
	ctx, stop := signalContext()
	defer stop()
	if err := reconcile(ctx); err != nil {
		return commandFailed(ctx, err)
	}
	return 0
}

// reconcile records the published verdict of certification jobs whose
// process is gone.
func reconcile(ctx context.Context) error {
	s, err := loadState()
	if err != nil {
		return err
	}
	type candidate struct {
		cert state.Cert
		pid  int
	}
	var candidates []candidate
	uniquePIDs := []int{}
	seenPID := map[int]bool{}
	for _, c := range s.Certs {
		if c.Status != "queued" && c.Status != "running" || c.SHA == "" {
			continue
		}
		pid := 0
		if parsed, err := strconv.Atoi(strings.TrimSpace(c.PID.String())); err == nil && parsed >= 2 {
			pid = parsed
			if !seenPID[pid] {
				seenPID[pid] = true
				uniquePIDs = append(uniquePIDs, pid)
			}
		}
		candidates = append(candidates, candidate{cert: c, pid: pid})
	}
	if len(candidates) == 0 {
		return nil
	}
	// Check live PIDs concurrently (bounded pool).
	livePID := make(map[int]bool, len(uniquePIDs))
	if len(uniquePIDs) > 0 {
		alive := make([]bool, len(uniquePIDs))
		workers := min(len(uniquePIDs), reconcileConcurrency)
		ch := make(chan int, len(uniquePIDs))
		for i := range uniquePIDs {
			ch <- i
		}
		close(ch)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range ch {
					alive[i] = certProcess(uniquePIDs[i], true) != 0
				}
			}()
		}
		wg.Wait()
		for i, pid := range uniquePIDs {
			if alive[i] {
				livePID[pid] = true
			}
		}
	}

	var dead []state.Cert
	uniqueSHAs := []string{}
	seenSHA := map[string]bool{}
	for _, cand := range candidates {
		if cand.pid != 0 && livePID[cand.pid] {
			continue
		}
		dead = append(dead, cand.cert)
		if !seenSHA[cand.cert.SHA] {
			seenSHA[cand.cert.SHA] = true
			uniqueSHAs = append(uniqueSHAs, cand.cert.SHA)
		}
	}
	if len(dead) == 0 {
		return nil
	}

	// Fetch commit statuses for each unique SHA concurrently with a bounded pool.
	type shaRes struct {
		statuses []certStatus
		err      error
	}
	shaResults := make([]shaRes, len(uniqueSHAs))
	fetchCtx, cancelFetch := context.WithCancel(ctx)
	defer cancelFetch()
	workers := min(len(uniqueSHAs), reconcileConcurrency)
	ch := make(chan int, len(uniqueSHAs))
	for i := range uniqueSHAs {
		ch <- i
	}
	close(ch)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range ch {
				if err := fetchCtx.Err(); err != nil {
					shaResults[i].err = err
					continue
				}
				if githubPause() > 0 {
					shaResults[i].err = &unavailableError{"github-unavailable", errors.New("GitHub rate limit pause active")}
					cancelFetch()
					continue
				}
				sha := uniqueSHAs[i]
				raw, err := landingGh(fetchCtx, ghTimeout, "api", fmt.Sprintf("repos/%s/commits/%s/statuses", P.Repo, sha))
				if err != nil {
					shaResults[i].err = err
					cancelFetch()
					continue
				}
				if raw.Code != 0 {
					shaResults[i].err = fmt.Errorf("gh api: %s", cmp.Or(strings.TrimSpace(raw.Stderr), "gh api failed"))
					cancelFetch()
					continue
				}
				var statuses []certStatus
				if err := json.Unmarshal([]byte(raw.Stdout), &statuses); err != nil {
					shaResults[i].err = fmt.Errorf("commit statuses of %s: %w", sha, err)
					cancelFetch()
					continue
				}
				shaResults[i].statuses = statuses
			}
		}()
	}
	wg.Wait()

	shaErrs := make([]error, len(uniqueSHAs))
	for i := range uniqueSHAs {
		shaErrs[i] = shaResults[i].err
	}
	if err := firstPoolErr(ctx, shaErrs...); err != nil {
		return err
	}
	statusesBySHA := make(map[string][]certStatus, len(uniqueSHAs))
	for i, sha := range uniqueSHAs {
		statusesBySHA[sha] = shaResults[i].statuses
	}

	updates := make([]certUpdate, 0, len(dead))
	for _, c := range dead {
		layer, ok := P.Cfg.Certification.Layers[c.Target]
		if !ok {
			layer = c.Target
		}
		if layer == "platform" {
			layer = P.HostSpec(c.Host).Platform
		}
		statuses := statusesBySHA[c.SHA]
		verdict := ""
		if i := slices.IndexFunc(statuses, func(r certStatus) bool { return r.Context == P.Cfg.Certification.StatusPrefix+layer }); i >= 0 {
			verdict = statuses[i].State
		}
		status := map[string]string{"success": "pass", "failure": "fail"}[verdict]
		if status == "" {
			status = "error"
		}
		updates = append(updates, certUpdate{
			PR:     c.PR,
			Target: c.Target,
			Status: status,
			SHA:    c.SHA,
			Host:   c.Host,
		})
	}
	if len(updates) == 0 {
		return nil
	}
	return updateState(func(s *state.State) error {
		for _, u := range updates {
			applyCert(s, u)
		}
		coordRefresh(s)
		return nil
	})
}
