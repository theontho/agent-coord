package meter

// Encrypted & authenticated remote bedside Protocol 4 transport over OpenSSH.
//
// Uses `ssh -o BatchMode=yes -o ConnectTimeout=3 -- <sshTarget> 'PATH=... exec bedside connect --stdio'`
// so OpenSSH handles both transport encryption and peer authentication end-to-end
// with zero extra dependencies, zero plaintext TCP, and zero token duplication.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	// remoteBedsideFetchTimeout bounds one remote bedside Protocol 4 fetch over SSH.
	remoteBedsideFetchTimeout = 10 * time.Second
	// remoteBedsideFinishedTTL caches finished job/session remote telemetry.
	remoteBedsideFinishedTTL = 60 * time.Second
	// remoteBedsideActiveTTL caches active job/session remote telemetry.
	remoteBedsideActiveTTL = 5 * time.Second
	// remoteBedsideInfoTTL caches per-host BedsideInfo (cores, GPU series, pricing)
	// across repeated remote queries to avoid redundant Protocol 4 Info RTTs.
	remoteBedsideInfoTTL = 10 * time.Minute
	// remoteBedsideErrorTTL backs off repeated lookups against an offline/unreachable
	// remote peer (cleared immediately by invalidateRemoteBedsideCache / `r` reload).
	remoteBedsideErrorTTL = 30 * time.Second
	// remoteBedsideCacheMaxEntries caps in-memory remote telemetry cache growth.
	remoteBedsideCacheMaxEntries = 64
	// remoteBedsideStderrCap bounds captured ssh/bedside stderr bytes per connection.
	remoteBedsideStderrCap = 4096
	// bedsideRemoteStdioCmd runs bedside's stdio bridge on the remote host.
	bedsideRemoteStdioCmd = `PATH="$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:$PATH" exec bedside connect --stdio`
)

var (
	// bedsideSSHCmdFn constructs the ssh exec.Cmd for a validated target.
	// Replaceable in tests to exercise bedsideStdioConn without invoking real ssh.
	bedsideSSHCmdFn = defaultBedsideSSHCmd

	// dialBedsideRemoteFn opens a Protocol 4 connection to a remote SSH target.
	// Replaceable in tests with an in-process fake Protocol 4 server.
	dialBedsideRemoteFn = dialBedsideSSH

	// remoteBedsideHistoryQueryFn queries host info and history over a remote
	// bedside Protocol 4 stream. Replaceable in tests when needed.
	remoteBedsideHistoryQueryFn = QueryRemoteBedsideHistoryOnce

	// remoteBedsideNowFn returns current wall time for cache TTL decisions.
	remoteBedsideNowFn = time.Now

	remoteBedsideCacheMu   sync.Mutex
	remoteBedsideCache     = map[remoteBedsideCacheKey]remoteBedsideCacheEntry{}
	remoteBedsideInfoCache = map[string]remoteBedsideInfoCacheEntry{}
	remoteBedsideErrCache  = map[remoteBedsideErrCacheKey]remoteBedsideErrEntry{}
)

type remoteBedsideInfoCacheEntry struct {
	info      BedsideInfo
	fetchedAt time.Time
}

// validateRemoteBedsideSSHTarget rejects empty targets, leading '-' option
// injection, whitespace, control characters, and shell metacharacters.
func validateRemoteBedsideSSHTarget(target string) error {
	t := strings.TrimSpace(target)
	if t == "" {
		return errors.New("empty SSH target")
	}
	if strings.HasPrefix(t, "-") {
		return fmt.Errorf("invalid SSH target %q: leading dash not allowed", t)
	}
	for _, r := range t {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("invalid SSH target %q: whitespace or control characters not allowed", t)
		}
		switch r {
		case ';', '&', '|', '`', '$', '(', ')', '<', '>', '\'', '"', '\\':
			return fmt.Errorf("invalid SSH target %q: disallowed character %q", t, r)
		}
	}
	return nil
}

// readFleetHostSSHAliases extracts explicit `[hosts.<name>] ssh = "..."` mappings
// from config.toml so short aliases resolve to their configured SSH targets.
func readFleetHostSSHAliases(path string) map[string]string {
	if path == "" {
		return nil
	}
	text, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	data, err := parseTOML(string(text))
	if err != nil || data == nil {
		return nil
	}
	raw, ok := data["hosts"]
	if !ok {
		return nil
	}
	tbl, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	var out map[string]string
	for name, v := range tbl {
		if name == "hosts" || name == "peers" || name == "list" || name == "include_local" {
			continue
		}
		entry, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if enabled, ok := entry["enabled"].(bool); ok && !enabled {
			continue
		}
		if sshTarget, ok := entry["ssh"].(string); ok && strings.TrimSpace(sshTarget) != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(sshTarget)
		}
	}
	return out
}

// stripSSHUser returns the host portion of an SSH spec (e.g. "user@host.ts.net"
// -> "host.ts.net", "alice@100.64.0.2" -> "100.64.0.2").
func stripSSHUser(target string) string {
	t := strings.TrimSpace(target)
	if idx := strings.LastIndex(t, "@"); idx >= 0 && idx+1 < len(t) {
		t = t[idx+1:]
	}
	return strings.TrimSpace(t)
}

// isIPLiteral reports whether host (with optional IPv6 brackets) is a literal IP address.
func isIPLiteral(host string) bool {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") && len(h) >= 2 {
		h = h[1 : len(h)-1]
	}
	_, err := netip.ParseAddr(h)
	return err == nil
}

// remoteBedsideCacheHostKey returns an unambiguous normalized host identity for
// cache lookup/storage/invalidation. Strips only an optional "user@" prefix and
// IPv6 brackets, never shortening IP addresses or distinct FQDNs.
func remoteBedsideCacheHostKey(host string) string {
	h := strings.ToLower(stripSSHUser(host))
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") && len(h) >= 2 {
		h = h[1 : len(h)-1]
	}
	return h
}

// resolveRemoteBedsideSSHTarget maps a short fleet host name (e.g. "lin-omarchy")
// to its configured SSH target using knownPeers and agent-coord's fleet/hosts
// configuration, falling back to host itself when already a valid SSH target.
func resolveRemoteBedsideSSHTarget(host string, knownPeers []string) (string, error) {
	h := strings.TrimSpace(host)
	if h == "" {
		return "", errors.New("empty remote host")
	}
	if err := validateRemoteBedsideSSHTarget(h); err != nil {
		return "", err
	}

	// 1. Check explicit [hosts.<alias>] ssh = "..." table in config.toml.
	if aliases := readFleetHostSSHAliases(fleetConfigPath()); len(aliases) > 0 {
		if target, ok := aliases[strings.ToLower(h)]; ok {
			if err := validateRemoteBedsideSSHTarget(target); err == nil {
				return target, nil
			}
		}
		hPart := stripSSHUser(h)
		if !isIPLiteral(hPart) {
			if sh := strings.ToLower(shortFleetHost(hPart)); sh != "" {
				if target, ok := aliases[sh]; ok {
					if err := validateRemoteBedsideSSHTarget(target); err == nil {
						return target, nil
					}
				}
			}
		}
	}

	// 2. Match against knownPeers first (explicit CLI/TUI peers), then fall back
	// to discovered fleet hosts from env/config.toml. Within each tier:
	//   a) exact string match
	//   b) exact full host-part match (ignoring only username, e.g. 100.64.0.3 == alice@100.64.0.3)
	//   c) unambiguous short-hostname match for non-IP hostnames only (never shorten IPs!)
	hPart := stripSSHUser(h)
	hIsIP := isIPLiteral(hPart)
	hShort := ""
	if !hIsIP {
		hShort = strings.ToLower(shortFleetHost(hPart))
	}

	matchTier := func(peers []string) (string, bool, error) {
		var hostPartMatch string
		var shortMatches []string
		seenShortTargets := map[string]bool{}
		for _, peer := range peers {
			p := strings.TrimSpace(peer)
			if p == "" || isLocalFleetTarget(p) {
				continue
			}
			if strings.EqualFold(p, h) {
				if err := validateRemoteBedsideSSHTarget(p); err != nil {
					return "", false, err
				}
				return p, true, nil
			}
			pPart := stripSSHUser(p)
			if hostPartMatch == "" && strings.EqualFold(pPart, hPart) {
				hostPartMatch = p
				continue
			}
			if !hIsIP && hShort != "" && !isIPLiteral(pPart) {
				if pShort := strings.ToLower(shortFleetHost(pPart)); pShort == hShort {
					key := strings.ToLower(p)
					if !seenShortTargets[key] {
						seenShortTargets[key] = true
						shortMatches = append(shortMatches, p)
					}
				}
			}
		}
		if hostPartMatch != "" {
			if err := validateRemoteBedsideSSHTarget(hostPartMatch); err != nil {
				return "", false, err
			}
			return hostPartMatch, true, nil
		}
		if len(shortMatches) == 1 {
			if err := validateRemoteBedsideSSHTarget(shortMatches[0]); err != nil {
				return "", false, err
			}
			return shortMatches[0], true, nil
		}
		return "", false, nil
	}

	if target, ok, err := matchTier(knownPeers); err != nil || ok {
		return target, err
	}
	if target, ok, err := matchTier(DiscoverFleetHosts(nil, "")); err != nil || ok {
		return target, err
	}
	return h, nil
}

// ---------------------------------------------------------------- stdio conn over SSH

func defaultBedsideSSHCmd(ctx context.Context, sshTarget string) *exec.Cmd {
	args := append([]string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=3"}, fleetSSHShareArgs()...)
	args = append(args, "--", sshTarget, bedsideRemoteStdioCmd)
	return exec.CommandContext(ctx, "ssh", args...)
}

type bedsideCappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	cap int
}

func (b *bedsideCappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.cap - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *bedsideCappedBuffer) FirstLine() string {
	b.mu.Lock()
	raw := b.buf.String()
	b.mu.Unlock()
	var fallback string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" {
			continue
		}
		if fallback == "" {
			fallback = line
		}
		if !strings.HasPrefix(line, "Warning:") {
			return line
		}
	}
	return fallback
}

// bedsideStdioConn wraps a child `ssh ... bedside connect --stdio` process as a
// bedsideConn with deadline support, context cancellation, bounded stderr capture,
// and guaranteed process reaping (zero zombies).
type bedsideStdioConn struct {
	cmd       *exec.Cmd
	cmdCancel context.CancelFunc
	stdin     *os.File
	stdout    *os.File
	stderr    *bedsideCappedBuffer

	mu            sync.Mutex
	closed        bool
	deadlineTimer *time.Timer
	abortErr      error
	stopCtx       func() bool

	waitDone  chan struct{}
	waitErr   error
	closeOnce sync.Once
}

func dialBedsideSSH(ctx context.Context, sshTarget string) (bedsideConn, error) {
	if err := validateRemoteBedsideSSHTarget(sshTarget); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Use explicit os.Pipe pairs rather than cmd.StdoutPipe/StdinPipe so the
	// background reaper can call cmd.Wait() safely without racing active Read()s.
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("bedside ssh stdin pipe: %w", err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, fmt.Errorf("bedside ssh stdout pipe: %w", err)
	}

	stderrBuf := &bedsideCappedBuffer{cap: remoteBedsideStderrCap}
	cmdCtx, cmdCancel := context.WithCancel(context.Background())
	cmd := bedsideSSHCmdFn(cmdCtx, sshTarget)
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		cmdCancel()
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
		return nil, fmt.Errorf("ssh %s: %w", sshTarget, err)
	}
	// Close child ends in parent immediately so EOF propagates cleanly.
	_ = inR.Close()
	_ = outW.Close()

	c := &bedsideStdioConn{
		cmd:       cmd,
		cmdCancel: cmdCancel,
		stdin:     inW,
		stdout:    outR,
		stderr:    stderrBuf,
		waitDone:  make(chan struct{}),
	}

	go func() {
		defer restoreTerminalOnPanic()
		werr := cmd.Wait()
		c.mu.Lock()
		c.waitErr = werr
		c.mu.Unlock()
		close(c.waitDone)
	}()

	c.mu.Lock()
	c.stopCtx = context.AfterFunc(ctx, func() {
		err := ctx.Err()
		if err == nil {
			err = context.Canceled
		}
		c.abort(err)
	})
	c.mu.Unlock()
	return c, nil
}

func (c *bedsideStdioConn) abort(reason error) {
	c.mu.Lock()
	if c.abortErr == nil {
		c.abortErr = reason
	}
	if c.deadlineTimer != nil {
		c.deadlineTimer.Stop()
		c.deadlineTimer = nil
	}
	c.mu.Unlock()
	_ = c.Close()
}

func (c *bedsideStdioConn) currentAbortErr() error {
	c.mu.Lock()
	err := c.abortErr
	c.mu.Unlock()
	return err
}

func (c *bedsideStdioConn) Read(p []byte) (int, error) {
	n, err := c.stdout.Read(p)
	if err != nil {
		if aerr := c.currentAbortErr(); aerr != nil {
			return n, aerr
		}
	}
	return n, err
}

func (c *bedsideStdioConn) Write(p []byte) (int, error) {
	n, err := c.stdin.Write(p)
	if err != nil {
		if aerr := c.currentAbortErr(); aerr != nil {
			return n, aerr
		}
	}
	return n, err
}

func (c *bedsideStdioConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	if c.deadlineTimer != nil {
		c.deadlineTimer.Stop()
		c.deadlineTimer = nil
	}
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	if t.IsZero() {
		c.mu.Unlock()
		return nil
	}
	d := time.Until(t)
	if d <= 0 {
		c.mu.Unlock()
		c.abort(os.ErrDeadlineExceeded)
		return nil
	}
	c.deadlineTimer = time.AfterFunc(d, func() {
		c.abort(os.ErrDeadlineExceeded)
	})
	c.mu.Unlock()
	return nil
}

// StderrSummary waits briefly for process exit if already closing and returns
// the first non-empty line written to stderr by ssh or bedside.
func (c *bedsideStdioConn) StderrSummary() string {
	if c == nil || c.stderr == nil {
		return ""
	}
	if line := c.stderr.FirstLine(); line != "" {
		return line
	}
	select {
	case <-c.waitDone:
	case <-time.After(150 * time.Millisecond):
	}
	return c.stderr.FirstLine()
}

// Close closes stdin (signaling bedside connect --stdio to exit cleanly),
// waits briefly for graceful exit (or kills immediately on abort so blocked
// stdout pipe reads unblock promptly on both Unix and Windows), reaps the
// child process, and closes stdout.
func (c *bedsideStdioConn) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		aborted := c.abortErr != nil
		if c.deadlineTimer != nil {
			c.deadlineTimer.Stop()
			c.deadlineTimer = nil
		}
		stopCtx := c.stopCtx
		c.stopCtx = nil
		c.mu.Unlock()

		if stopCtx != nil {
			stopCtx()
		}

		// Close stdin first so remote `bedside connect --stdio` observes EOF and exits.
		_ = c.stdin.Close()

		if aborted {
			// On timeout/cancel, cancel cmdCtx immediately so exec.CommandContext
			// terminates the child, closes its stdout write-end, and unblocks any
			// pending Read() promptly on both Unix and Windows.
			if c.cmdCancel != nil {
				c.cmdCancel()
			}
		} else {
			select {
			case <-c.waitDone:
				if c.cmdCancel != nil {
					c.cmdCancel()
				}
				_ = c.stdout.Close()
				return
			case <-time.After(250 * time.Millisecond):
			}
			if c.cmdCancel != nil {
				c.cmdCancel()
			}
		}

		select {
		case <-c.waitDone:
		case <-time.After(1 * time.Second):
		}
		_ = c.stdout.Close()
	})
	return nil
}

// ---------------------------------------------------------------- Protocol 4 remote query

type bedsideStderrReporter interface {
	StderrSummary() string
}

func formatRemoteBedsideError(sshTarget string, conn bedsideConn, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Errorf("remote bedside timeout (%s)", sshTarget)
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	var stderrMsg string
	if rep, ok := conn.(bedsideStderrReporter); ok {
		stderrMsg = strings.TrimSpace(rep.StderrSummary())
	}
	if stderrMsg != "" {
		// Replace terse EOF / closed-pipe errors with ssh/bedside's real diagnostic.
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "broken pipe") || strings.Contains(err.Error(), "closed") {
			return errors.New(stderrMsg)
		}
		return fmt.Errorf("%s (%v)", stderrMsg, err)
	}
	return err
}

// QueryRemoteBedsideHistoryOnce opens one encrypted+authenticated Protocol 4
// stream to sshTarget (`ssh ... bedside connect --stdio`), fetches host Info
// (for remote core count & GPU series discovery) and history buckets over
// [start, end), then closes and reaps the SSH process cleanly.
func QueryRemoteBedsideHistoryOnce(ctx context.Context, sshTarget string, start, end int64, step uint32, metrics []string) (*BedsideHistory, BedsideInfo, error) {
	if err := validateRemoteBedsideSSHTarget(sshTarget); err != nil {
		return nil, BedsideInfo{}, err
	}
	if end <= start {
		return nil, BedsideInfo{}, fmt.Errorf("bedside history: invalid range [%d, %d)", start, end)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, remoteBedsideFetchTimeout)
		defer cancel()
	}

	conn, err := dialBedsideRemoteFn(ctx, sshTarget)
	if err != nil {
		return nil, BedsideInfo{}, err
	}
	defer conn.Close()

	deadline := time.Now().Add(remoteBedsideFetchTimeout)
	if d, ok := ctx.Deadline(); ok {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)

	if err := bedsideHandshake(conn); err != nil {
		return nil, BedsideInfo{}, formatRemoteBedsideError(sshTarget, conn, err)
	}

	// Reuse cached remote BedsideInfo (cores, GPU power series, currency) within
	// TTL to skip a full Protocol 4 round-trip on repeated queries to the same host.
	info, infoCached := remoteBedsideInfoCacheGet(sshTarget)
	if !infoCached {
		if err := writeBedsideFrame(conn, bedsideReqInfo, nil); err != nil {
			return nil, BedsideInfo{}, formatRemoteBedsideError(sshTarget, conn, err)
		}
		ty, payload, err := readBedsideFrame(conn)
		if err != nil {
			return nil, BedsideInfo{}, formatRemoteBedsideError(sshTarget, conn, err)
		}
		switch ty {
		case bedsideRespInfo:
			info = parseBedsideInfo(payload)
			remoteBedsideInfoCachePut(sshTarget, info)
		case bedsideRespErr:
			// Tolerate daemons that decline Info while still serving Query.
		default:
			return nil, BedsideInfo{}, fmt.Errorf("bedside info: unexpected frame %q", ty)
		}
	}

	// Include any host-specific GPU power series announced in Info (e.g. a0.pw, p.gpu).
	reqMetrics := append([]string(nil), metrics...)
	if len(info.GPUPowerSeries) > 0 {
		seen := make(map[string]bool, len(reqMetrics))
		for _, m := range reqMetrics {
			seen[m] = true
		}
		for _, pw := range info.GPUPowerSeries {
			if pw != "" && !seen[pw] {
				seen[pw] = true
				reqMetrics = append(reqMetrics, pw)
			}
		}
	}

	if step == 0 {
		step = 1
	}
	if err := writeBedsideFrame(conn, bedsideReqQuery, encodeBedsideQueryReq(start, end, step, reqMetrics)); err != nil {
		return nil, info, formatRemoteBedsideError(sshTarget, conn, err)
	}
	ty, resp, err := readBedsideFrame(conn)
	if err != nil {
		return nil, info, formatRemoteBedsideError(sshTarget, conn, err)
	}
	if ty == bedsideRespErr {
		return nil, info, fmt.Errorf("bedside error: %s", strings.TrimSpace(string(resp)))
	}
	if ty != bedsideRespCompact {
		return nil, info, fmt.Errorf("bedside history: unexpected frame %q", ty)
	}
	hist, err := decodeBedsideHistory(resp)
	if err != nil {
		return nil, info, err
	}
	return hist, info, nil
}

// ---------------------------------------------------------------- in-memory cache

type remoteBedsideCacheKey struct {
	host  string
	kind  string // "job" or "session"
	id    string
	start int64
	end   int64
}

type remoteBedsideCacheEntry struct {
	hist      *BedsideHistory
	info      BedsideInfo
	sshTarget string
	fetchedAt time.Time
	ttl       time.Duration
}

type remoteBedsideErrCacheKey struct {
	host string
	kind string // "job" or "session"
}

type remoteBedsideErrEntry struct {
	err       error
	sshTarget string
	expiresAt time.Time
}

func makeRemoteBedsideCacheKey(host, kind, id string, start, end int64, active bool) remoteBedsideCacheKey {
	normHost := remoteBedsideCacheHostKey(host)
	keyEnd := end
	if active {
		// Active jobs/sessions advance EndTS every second; ignore EndTS drift within the 5s TTL.
		keyEnd = 0
	}
	return remoteBedsideCacheKey{
		host:  normHost,
		kind:  kind,
		id:    strings.TrimSpace(id),
		start: start,
		end:   keyEnd,
	}
}

func remoteBedsideCacheGet(host, kind, id string, start, end int64, active bool) (*BedsideHistory, BedsideInfo, string, bool) {
	key := makeRemoteBedsideCacheKey(host, kind, id, start, end, active)
	now := remoteBedsideNowFn()
	remoteBedsideCacheMu.Lock()
	defer remoteBedsideCacheMu.Unlock()
	ent, ok := remoteBedsideCache[key]
	if !ok {
		return nil, BedsideInfo{}, "", false
	}
	if now.Sub(ent.fetchedAt) > ent.ttl {
		delete(remoteBedsideCache, key)
		return nil, BedsideInfo{}, "", false
	}
	return ent.hist, ent.info, ent.sshTarget, true
}

func remoteBedsideCachePut(host, kind, id string, start, end int64, active bool, hist *BedsideHistory, info BedsideInfo, sshTarget string) {
	if hist == nil {
		return
	}
	key := makeRemoteBedsideCacheKey(host, kind, id, start, end, active)
	ttl := remoteBedsideFinishedTTL
	if active {
		ttl = remoteBedsideActiveTTL
	}
	now := remoteBedsideNowFn()

	remoteBedsideCacheMu.Lock()
	defer remoteBedsideCacheMu.Unlock()
	if remoteBedsideCache == nil {
		remoteBedsideCache = map[remoteBedsideCacheKey]remoteBedsideCacheEntry{}
	}
	if len(remoteBedsideCache) >= remoteBedsideCacheMaxEntries {
		// Evict expired entries first, then oldest entry if still full.
		var oldestKey remoteBedsideCacheKey
		var oldestTime time.Time
		hasOldest := false
		for k, v := range remoteBedsideCache {
			if now.Sub(v.fetchedAt) > v.ttl {
				delete(remoteBedsideCache, k)
				continue
			}
			if !hasOldest || v.fetchedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.fetchedAt
				hasOldest = true
			}
		}
		if len(remoteBedsideCache) >= remoteBedsideCacheMaxEntries && hasOldest {
			delete(remoteBedsideCache, oldestKey)
		}
	}
	remoteBedsideCache[key] = remoteBedsideCacheEntry{
		hist:      hist,
		info:      info,
		sshTarget: sshTarget,
		fetchedAt: now,
		ttl:       ttl,
	}
	delete(remoteBedsideErrCache, remoteBedsideErrCacheKey{host: key.host, kind: key.kind})
}

// remoteBedsideErrCacheGet returns a cached negative error for an offline or
// unreachable peer if still within remoteBedsideErrorTTL.
func remoteBedsideErrCacheGet(host, kind string) (sshTarget string, err error, ok bool) {
	normHost := remoteBedsideCacheHostKey(host)
	if normHost == "" {
		return "", nil, false
	}
	key := remoteBedsideErrCacheKey{host: normHost, kind: kind}
	now := remoteBedsideNowFn()
	remoteBedsideCacheMu.Lock()
	defer remoteBedsideCacheMu.Unlock()
	ent, found := remoteBedsideErrCache[key]
	if !found {
		return "", nil, false
	}
	if !now.Before(ent.expiresAt) {
		delete(remoteBedsideErrCache, key)
		return "", nil, false
	}
	return ent.sshTarget, ent.err, true
}

// remoteBedsideErrCachePut records a host-level failure for remoteBedsideErrorTTL
// so repeated lookups against an offline peer fail fast without re-dialing SSH.
// Caller-side cancellations and deadlines (context.Canceled, context.DeadlineExceeded)
// are never cached as host failures.
func remoteBedsideErrCachePut(host, kind, sshTarget string, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	normHost := remoteBedsideCacheHostKey(host)
	if normHost == "" {
		return
	}
	now := remoteBedsideNowFn()
	key := remoteBedsideErrCacheKey{host: normHost, kind: kind}

	remoteBedsideCacheMu.Lock()
	defer remoteBedsideCacheMu.Unlock()
	if remoteBedsideErrCache == nil {
		remoteBedsideErrCache = map[remoteBedsideErrCacheKey]remoteBedsideErrEntry{}
	}
	if len(remoteBedsideErrCache) >= remoteBedsideCacheMaxEntries {
		var oldestKey remoteBedsideErrCacheKey
		var oldestExp time.Time
		hasOldest := false
		for k, v := range remoteBedsideErrCache {
			if !now.Before(v.expiresAt) {
				delete(remoteBedsideErrCache, k)
				continue
			}
			if !hasOldest || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
				hasOldest = true
			}
		}
		if len(remoteBedsideErrCache) >= remoteBedsideCacheMaxEntries && hasOldest {
			delete(remoteBedsideErrCache, oldestKey)
		}
	}
	remoteBedsideErrCache[key] = remoteBedsideErrEntry{
		err:       err,
		sshTarget: sshTarget,
		expiresAt: now.Add(remoteBedsideErrorTTL),
	}
}

func cloneBedsideInfo(in BedsideInfo) BedsideInfo {
	cp := in
	if len(in.GPUPowerSeries) > 0 {
		cp.GPUPowerSeries = append([]string(nil), in.GPUPowerSeries...)
	}
	if len(in.Raw) > 0 {
		cp.Raw = make(map[string]string, len(in.Raw))
		for k, v := range in.Raw {
			cp.Raw[k] = v
		}
	}
	return cp
}

func remoteBedsideInfoCacheGet(host string) (BedsideInfo, bool) {
	key := remoteBedsideCacheHostKey(host)
	if key == "" {
		return BedsideInfo{}, false
	}
	now := remoteBedsideNowFn()
	remoteBedsideCacheMu.Lock()
	defer remoteBedsideCacheMu.Unlock()
	ent, ok := remoteBedsideInfoCache[key]
	if !ok {
		return BedsideInfo{}, false
	}
	if now.Sub(ent.fetchedAt) > remoteBedsideInfoTTL {
		delete(remoteBedsideInfoCache, key)
		return BedsideInfo{}, false
	}
	return cloneBedsideInfo(ent.info), true
}

func remoteBedsideInfoCachePut(host string, info BedsideInfo) {
	key := remoteBedsideCacheHostKey(host)
	if key == "" {
		return
	}
	now := remoteBedsideNowFn()
	remoteBedsideCacheMu.Lock()
	defer remoteBedsideCacheMu.Unlock()
	if remoteBedsideInfoCache == nil {
		remoteBedsideInfoCache = map[string]remoteBedsideInfoCacheEntry{}
	}
	if len(remoteBedsideInfoCache) >= remoteBedsideCacheMaxEntries {
		for k, v := range remoteBedsideInfoCache {
			if now.Sub(v.fetchedAt) > remoteBedsideInfoTTL {
				delete(remoteBedsideInfoCache, k)
			}
		}
		if len(remoteBedsideInfoCache) >= remoteBedsideCacheMaxEntries {
			remoteBedsideInfoCache = map[string]remoteBedsideInfoCacheEntry{}
		}
	}
	remoteBedsideInfoCache[key] = remoteBedsideInfoCacheEntry{
		info:      cloneBedsideInfo(info),
		fetchedAt: now,
	}
}

// invalidateRemoteBedsideCache removes cached remote telemetry entries for one
// (host, kind, id), called on `r` reload in Job View or Session View, and clears
// any negative error backoff for that host so explicit reloads retry immediately.
func invalidateRemoteBedsideCache(host, kind, id string) {
	normHost := remoteBedsideCacheHostKey(host)
	normID := strings.TrimSpace(id)
	remoteBedsideCacheMu.Lock()
	defer remoteBedsideCacheMu.Unlock()
	for k := range remoteBedsideCache {
		if k.kind == kind && k.id == normID && (normHost == "" || k.host == normHost) {
			delete(remoteBedsideCache, k)
		}
	}
	if normHost != "" {
		delete(remoteBedsideInfoCache, normHost)
	}
	for ek := range remoteBedsideErrCache {
		if (kind == "" || ek.kind == kind) && (normHost == "" || ek.host == normHost) {
			delete(remoteBedsideErrCache, ek)
		}
	}
}

// clearRemoteBedsideCache wipes all cached remote bedside telemetry entries.
func clearRemoteBedsideCache() {
	remoteBedsideCacheMu.Lock()
	remoteBedsideCache = map[remoteBedsideCacheKey]remoteBedsideCacheEntry{}
	remoteBedsideInfoCache = map[string]remoteBedsideInfoCacheEntry{}
	remoteBedsideErrCache = map[remoteBedsideErrCacheKey]remoteBedsideErrEntry{}
	remoteBedsideCacheMu.Unlock()
}

type hostReplacement struct {
	raw   string
	alias string
}

func appendHostReplacements(dst []hostReplacement, raw, aliasHost string, r *tuiPrivacyRedactor) []hostReplacement {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return dst
	}
	repl := aliasHost
	if repl == "" && r != nil {
		repl = r.host(raw)
	}
	if repl == "" {
		return dst
	}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || s == repl {
			return
		}
		dst = append(dst, hostReplacement{raw: s, alias: repl})
	}
	add(raw)
	hostPart := stripSSHUser(raw)
	if hostPart != "" && hostPart != raw {
		add(hostPart)
	}
	// Only add shortened label for non-IP hostnames so IPv4 octets (e.g. "100")
	// never corrupt percentages or numeric text.
	if hostPart != "" && !isIPLiteral(hostPart) {
		if sh := shortFleetHost(hostPart); sh != "" && sh != hostPart && sh != raw {
			add(sh)
		}
	}
	return dst
}

func applyHostReplacementsLongestFirst(text string, reps []hostReplacement) string {
	if text == "" || len(reps) == 0 {
		return text
	}
	sort.Slice(reps, func(i, j int) bool {
		if len(reps[i].raw) != len(reps[j].raw) {
			return len(reps[i].raw) > len(reps[j].raw)
		}
		return reps[i].raw < reps[j].raw
	})
	out := text
	seen := make(map[string]bool, len(reps))
	for _, rep := range reps {
		if rep.raw == "" || seen[rep.raw] {
			continue
		}
		seen[rep.raw] = true
		out = strings.ReplaceAll(out, rep.raw, rep.alias)
	}
	return out
}

// scrubRemoteHostInError replaces any occurrences of rawSSHTarget, rawHost, or
// non-IP shortHost longest-first with aliasHost before generic privacy scrubbing.
func scrubRemoteHostInError(errText, rawHost, rawSSHTarget, aliasHost string, r *tuiPrivacyRedactor) string {
	if errText == "" || r == nil || r.level <= 0 {
		return errText
	}
	var reps []hostReplacement
	reps = appendHostReplacements(reps, rawSSHTarget, aliasHost, r)
	reps = appendHostReplacements(reps, rawHost, aliasHost, r)
	return r.scrubText(applyHostReplacementsLongestFirst(errText, reps))
}
