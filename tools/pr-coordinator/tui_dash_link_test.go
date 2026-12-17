package prcoord

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theontho/agent-coord/tools/pr-coordinator/internal/config"
)

func TestTuiDeriveDashboardURL(t *testing.T) {
	tests := []struct {
		name     string
		cfg      *config.Config
		noConfig bool
		wantURL  string
		wantDial string
	}{
		{
			name:     "nil project",
			cfg:      nil,
			wantURL:  "",
			wantDial: "",
		},
		{
			name:     "missing config suppresses URL",
			cfg:      config.Default(),
			noConfig: true,
			wantURL:  "",
			wantDial: "",
		},
		{
			name:     "defaults produce loopback 8787",
			cfg:      config.Default(),
			wantURL:  "http://127.0.0.1:8787",
			wantDial: "127.0.0.1:8787",
		},
		{
			name: "explicit host and port",
			cfg: func() *config.Config {
				c := config.Default()
				c.Dashboard.Host = "100.64.1.9"
				c.Dashboard.Port = 9090
				return c
			}(),
			wantURL:  "http://100.64.1.9:9090",
			wantDial: "100.64.1.9:9090",
		},
		{
			name: "0.0.0.0 bind normalizes to 127.0.0.1",
			cfg: func() *config.Config {
				c := config.Default()
				c.Dashboard.Host = "0.0.0.0"
				c.Dashboard.Port = 8765
				return c
			}(),
			wantURL:  "http://127.0.0.1:8765",
			wantDial: "127.0.0.1:8765",
		},
		{
			name: "empty bind host normalizes to 127.0.0.1",
			cfg: func() *config.Config {
				c := config.Default()
				c.Dashboard.Host = ""
				c.Dashboard.Port = 8787
				return c
			}(),
			wantURL:  "http://127.0.0.1:8787",
			wantDial: "127.0.0.1:8787",
		},
		{
			name: "ipv6 wildcard :: normalizes to [::1]",
			cfg: func() *config.Config {
				c := config.Default()
				c.Dashboard.Host = "::"
				c.Dashboard.Port = 8787
				return c
			}(),
			wantURL:  "http://[::1]:8787",
			wantDial: "[::1]:8787",
		},
		{
			name: "bracketed ipv6 wildcard [::] normalizes to [::1]",
			cfg: func() *config.Config {
				c := config.Default()
				c.Dashboard.Host = "[::]"
				c.Dashboard.Port = 8787
				return c
			}(),
			wantURL:  "http://[::1]:8787",
			wantDial: "[::1]:8787",
		},
		{
			name: "explicit https url defaults dial port to 443",
			cfg: func() *config.Config {
				c := config.Default()
				c.Dashboard.URL = "https://coord.tailnet.ts.net"
				return c
			}(),
			wantURL:  "https://coord.tailnet.ts.net",
			wantDial: "coord.tailnet.ts.net:443",
		},
		{
			name: "explicit url takes precedence over host and port",
			cfg: func() *config.Config {
				c := config.Default()
				c.Dashboard.Host = "127.0.0.1"
				c.Dashboard.Port = 8787
				c.Dashboard.URL = "http://coord.lan:8080/ui"
				return c
			}(),
			wantURL:  "http://coord.lan:8080/ui",
			wantDial: "coord.lan:8080",
		},
		{
			name: "explicit url with 0.0.0.0 normalizes to loopback",
			cfg: func() *config.Config {
				c := config.Default()
				c.Dashboard.URL = "http://0.0.0.0:8787"
				return c
			}(),
			wantURL:  "http://127.0.0.1:8787",
			wantDial: "127.0.0.1:8787",
		},
		{
			name: "ephemeral port 0 without explicit url yields empty",
			cfg: func() *config.Config {
				c := config.Default()
				c.Dashboard.Port = 0
				return c
			}(),
			wantURL:  "",
			wantDial: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var proj *Project
			if tc.cfg != nil {
				proj = &Project{Name: "demo", Cfg: tc.cfg}
			}
			gotURL, gotDial := tuiDeriveDashboardURL(proj, tc.noConfig)
			if gotURL != tc.wantURL || gotDial != tc.wantDial {
				t.Fatalf("got (%q, %q), want (%q, %q)", gotURL, gotDial, tc.wantURL, tc.wantDial)
			}
		})
	}
}

func TestTuiOSC8ZeroWidthAndFit(t *testing.T) {
	rawURL := "http://127.0.0.1:8787"
	linked := tuiHyperlink(rawURL, rawURL, true)
	if !strings.Contains(linked, "\x1b]8;;"+rawURL+"\x1b\\") {
		t.Fatalf("expected OSC 8 open sequence in %q", linked)
	}
	if !strings.HasSuffix(linked, "\x1b]8;;\x1b\\") {
		t.Fatalf("expected OSC 8 close sequence in %q", linked)
	}
	if got := tuiVisibleWidth(linked); got != len(rawURL) {
		t.Fatalf("tuiVisibleWidth(OSC 8 link) = %d, want %d", got, len(rawURL))
	}
	if got := stripANSI(linked); got != rawURL {
		t.Fatalf("stripANSI(OSC 8 link) = %q, want %q", got, rawURL)
	}

	// Disabled or unsafe URLs never emit OSC 8.
	if got := tuiHyperlink(rawURL, rawURL, false); got != rawURL {
		t.Fatalf("emitOSC8=false emitted escapes: %q", got)
	}
	for _, bad := range []string{"file:///etc/passwd", "javascript:alert(1)", "http://a\x07b", "http://a b"} {
		if got := tuiHyperlink(bad, "click", true); got != "click" {
			t.Fatalf("unsafe URL %q emitted OSC 8: %q", bad, got)
		}
	}

	// tuiFit preserves valid OSC 8 at 0 visible width and pads to exact width.
	fitted := tuiFit(" "+linked+" ok", 30)
	if got := tuiVisibleWidth(fitted); got != 30 {
		t.Fatalf("tuiVisibleWidth(fitted) = %d, want 30", got)
	}
	if !strings.Contains(fitted, "\x1b]8;;"+rawURL+"\x1b\\") {
		t.Fatalf("tuiFit dropped valid OSC 8 sequence: %q", fitted)
	}

	// Truncating inside an OSC 8 hyperlink closes it cleanly before padding.
	clipped := tuiFit("\x1b[36m"+linked+"\x1b[0m", 10)
	if got := tuiVisibleWidth(clipped); got != 10 {
		t.Fatalf("tuiVisibleWidth(clipped) = %d, want 10", got)
	}
	if !strings.Contains(clipped, "\x1b]8;;\x1b\\") {
		t.Fatalf("truncated OSC 8 was not closed: %q", clipped)
	}
	if got := stripANSI(clipped); got != rawURL[:10] {
		t.Fatalf("stripANSI(clipped) = %q, want %q", got, rawURL[:10])
	}

	// Untrusted OSC sequences (OSC 52 clipboard, file:// OSC 8) are dropped by tuiFit.
	malicious := "ok\x1b]52;c;ZGF0YQ==\x07\x1b]8;;file:///etc/passwd\x1b\\bad\x1b]8;;\x1b\\"
	safe := tuiFit(malicious, 10)
	if strings.Contains(safe, "\x1b]52;") || strings.Contains(safe, "file://") {
		t.Fatalf("tuiFit leaked untrusted OSC sequence: %q", safe)
	}
	if got := tuiVisibleWidth(safe); got != 10 {
		t.Fatalf("tuiVisibleWidth(safe) = %d, want 10", got)
	}
}

func TestTuiDashLinkOverviewGeometryAndOSC8(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview"})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)
	m.dashStatus = "online"

	sizes := [][2]int{{140, 36}, {100, 28}, {44, 24}}
	for _, sz := range sizes {
		for _, color := range []bool{true, false} {
			frame := m.renderFrame(sz[0], sz[1], color)
			label := fmt.Sprintf("overview-dash/%dx%d/color=%v", sz[0], sz[1], color)
			assertPRCoordFrameGeometry(t, frame, sz[0], sz[1], label)

			plain := stripANSI(frame)
			if !strings.Contains(plain, "http://127.0.0.1:8787") {
				t.Errorf("%s: missing dashboard URL in frame:\n%s", label, plain)
			}
			// Verify the full-width Web Dash row has intact left & right box borders.
			foundDashRow := false
			for li, line := range strings.Split(plain, "\n") {
				if strings.Contains(line, "http://127.0.0.1:8787") {
					foundDashRow = true
					if !strings.HasPrefix(line, "│") || !strings.HasSuffix(line, "│") {
						t.Errorf("%s: Web Dash line %d box borders misaligned: %q", label, li+1, line)
					}
				}
			}
			if !foundDashRow {
				t.Errorf("%s: Web Dash row not found", label)
			}
			hasOSC8 := strings.Contains(frame, "\x1b]8;;http://127.0.0.1:8787\x1b\\")
			if color && !hasOSC8 {
				t.Errorf("%s: expected OSC 8 hyperlink when color=true and privacy=0", label)
			}
			if !color && hasOSC8 {
				t.Errorf("%s: unexpected OSC 8 hyperlink when color=false", label)
			}
		}
	}
}

func TestTuiDashLinkPrivacyRedaction(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		rawURL    string
		forbidden []string
		wantSub   string
	}{
		{
			name:      "tailnet url with path and query",
			rawURL:    "https://coord-box.tail9876.ts.net:8765/secret-proj?token=xyz",
			forbidden: []string{"coord-box", "tail9876", "ts.net", "token=xyz"},
			wantSub:   "https://host-",
		},
		{
			name:      "tailscale IP with port",
			rawURL:    "http://100.64.42.7:8765",
			forbidden: []string{"100.64.42.7"},
			wantSub:   ":8765",
		},
		{
			name:      "matches fleet host ssh alias",
			rawURL:    "http://gpu-box-01.ts.net:8787",
			forbidden: []string{"gpu-box-01.ts.net", "gpu-box-01"},
			wantSub:   ":8787",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			proj.Cfg.Dashboard.URL = tc.rawURL
			m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview"})
			m.snap = tuiLoadLocalSnapshot(proj, false, now)
			m.dashStatus = "online"
			m.openURL = func(u string) error { return nil }

			// Open once so footer notice contains the raw URL; verify notice is scrubbed too.
			m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'o'})

			for _, level := range []int{1, 2} {
				m.privacy = level
				for _, sz := range [][2]int{{140, 36}, {44, 24}} {
					frame := m.renderFrame(sz[0], sz[1], true)
					label := fmt.Sprintf("%s/privacy=%d/%dx%d", tc.name, level, sz[0], sz[1])
					assertPRCoordFrameGeometry(t, frame, sz[0], sz[1], label)

					if strings.Contains(frame, "\x1b]8;;") {
						t.Errorf("%s: OSC 8 hyperlink must be disabled when privacy=%d", label, level)
					}
					for _, secret := range tc.forbidden {
						if strings.Contains(frame, secret) {
							t.Errorf("%s: leaked raw secret %q in ANSI frame:\n%s", label, secret, stripANSI(frame))
						}
					}
					plain := stripANSI(frame)
					if sz[0] >= 100 && !strings.Contains(plain, tc.wantSub) {
						t.Errorf("%s: expected redacted URL containing %q in:\n%s", label, tc.wantSub, plain)
					}
				}
			}
		})
	}
}

func TestTuiDashLinkOpenKeyAndClick(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview"})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)
	m.dashStatus = "online"

	var opened []string
	var openErr error
	m.openURL = func(u string) error {
		opened = append(opened, u)
		return openErr
	}

	// Render so layout hit-zone for Web Dash row is populated and verify o:web hint.
	frame := stripANSI(m.renderFrame(140, 36, false))
	if !strings.Contains(frame, "o:web") {
		t.Fatalf("expected o:web hint in 1:Overview footer:\n%s", frame)
	}
	if m.layout.dashLinkRow <= 0 {
		t.Fatalf("expected populated dashLinkRow, got %d", m.layout.dashLinkRow)
	}

	// 1. Pressing 'o' on 1:Overview invokes opener and sets footer notice.
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'o'})
	if len(opened) != 1 || opened[0] != "http://127.0.0.1:8787" {
		t.Fatalf("expected opener called with http://127.0.0.1:8787, got %v", opened)
	}
	if !strings.Contains(m.notice, "opened http://127.0.0.1:8787") {
		t.Fatalf("unexpected notice: %q", m.notice)
	}

	// 2. Clicking the Web Dash row invokes opener.
	m.handleKey(tuiKeyEvent{
		kind:     keyMouse,
		mouseBtn: 0,
		mouseCol: m.layout.dashLinkCols.start + 5,
		mouseRow: m.layout.dashLinkRow,
	})
	if len(opened) != 2 || opened[1] != "http://127.0.0.1:8787" {
		t.Fatalf("expected mouse click to invoke opener, got %v", opened)
	}

	// 3. Opener error surfaces cleanly in footer notice.
	openErr = errors.New("xdg-open not found")
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'o'})
	if !strings.Contains(m.notice, "open failed: xdg-open not found") {
		t.Fatalf("expected error notice, got %q", m.notice)
	}
	openErr = nil

	// 4. Pressing 'o' on another tab does NOT invoke opener.
	prevCalls := len(opened)
	m.tab = tuiTabPRs
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'o'})
	if len(opened) != prevCalls {
		t.Fatalf("pressing 'o' on 2:PRs should not open dashboard")
	}

	// 5. Pressing 'o' inside the answer modal types 'o' instead of opening dashboard.
	m.tab = tuiTabOverview
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'a'})
	if !m.answer.open {
		t.Fatalf("expected answer modal to open on fixture with pending asks")
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'o'})
	if len(opened) != prevCalls {
		t.Fatalf("pressing 'o' inside answer modal must not open dashboard")
	}
	if string(m.answer.input) != "o" {
		t.Fatalf("expected 'o' typed into answer modal, got %q", string(m.answer.input))
	}
	m.handleKey(tuiKeyEvent{kind: keyEsc})

	// 6. When no dashboard URL is configured, o:web is omitted and 'o' does not invoke opener.
	m.snap.dashURL = ""
	m.snap.dashDialAddr = ""
	noURLFrame := stripANSI(m.renderFrame(140, 36, false))
	if strings.Contains(noURLFrame, "o:web") {
		t.Fatalf("o:web hint should be omitted when no dashboard URL is configured:\n%s", noURLFrame)
	}
	if m.layout.dashLinkRow != 0 {
		t.Fatalf("dashLinkRow should be 0 when no dashboard URL is configured, got %d", m.layout.dashLinkRow)
	}
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'o'})
	if len(opened) != prevCalls {
		t.Fatalf("opener should not be called when dashURL is empty")
	}
	if !strings.Contains(m.notice, "no dashboard URL configured") {
		t.Fatalf("unexpected notice when unconfigured: %q", m.notice)
	}
}

func TestTuiDashLinkCLIDumpKeysOpen(t *testing.T) {
	c, _ := buildRichTuiFixture(t)
	var called string
	orig := tuiOpenURLFn
	tuiOpenURLFn = func(u string) error {
		called = u
		return nil
	}
	t.Cleanup(func() { tuiOpenURLFn = orig })

	res := c.Run(Opts{}, "tui", "--dump", "120x36", "--keys", "o")
	if res.Code != 0 {
		t.Fatalf("tui --dump --keys o failed (%d): %s", res.Code, res.Stderr)
	}
	if called != "http://127.0.0.1:8787" {
		t.Fatalf("expected CLI opener called with http://127.0.0.1:8787, got %q", called)
	}
	if !strings.Contains(res.Stdout, "Web Dash: http://127.0.0.1:8787") {
		t.Fatalf("expected Web Dash line in CLI dump:\n%s", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "opened http://127.0.0.1:8787") {
		t.Fatalf("expected opened notice in CLI dump:\n%s", res.Stdout)
	}
}

func TestTuiBrowserCommandPerOS(t *testing.T) {
	u := "http://127.0.0.1:8787"
	for _, tc := range []struct {
		goos string
		want []string
	}{
		{"darwin", []string{"open", u}},
		{"linux", []string{"xdg-open", u}},
		{"windows", []string{"rundll32", "url.dll,FileProtocolHandler", u}},
	} {
		got, err := tuiBrowserCommand(tc.goos, u)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.goos, err)
		}
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Fatalf("%s: got %v, want %v", tc.goos, got, tc.want)
		}
	}
	if _, err := tuiBrowserCommand("linux", "file:///etc/passwd"); err == nil {
		t.Fatal("expected error for non-http URL")
	}
}

func TestTuiDashLinkReachabilityStatesAndProbe(t *testing.T) {
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	var probeCalls atomic.Int32
	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview"})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)
	m.dashProbe = func(ctx context.Context, addr string) bool {
		probeCalls.Add(1)
		return true
	}

	statusExpectations := []struct {
		status       string
		wantWide     string
		wantNarrow   string
		forbidAlways string
	}{
		{"online", "(online · o:open)", "● on", "offline"},
		{"offline", "(offline · run: pr-coord dashboard)", "○ off", "online"},
		{"checking", "(checking...)", "◌ …", "online"},
		{"configured", "(configured · o:open)", "o:open", "online"},
	}

	for _, tc := range statusExpectations {
		m.dashStatus = tc.status
		wide := stripANSI(m.renderFrame(140, 36, true))
		if !strings.Contains(wide, tc.wantWide) {
			t.Errorf("status=%q wide: expected %q in:\n%s", tc.status, tc.wantWide, wide)
		}
		if strings.Contains(wide, tc.forbidAlways) {
			t.Errorf("status=%q wide: unexpected %q in:\n%s", tc.status, tc.forbidAlways, wide)
		}
		narrow := stripANSI(m.renderFrame(44, 24, true))
		if !strings.Contains(narrow, tc.wantNarrow) {
			t.Errorf("status=%q narrow: expected %q in:\n%s", tc.status, tc.wantNarrow, narrow)
		}
	}
	if n := probeCalls.Load(); n != 0 {
		t.Fatalf("renderFrame must never invoke dashProbe (got %d calls)", n)
	}

	// Verify applyDashProbeResult ignores stale seq / wrong addr and applies matching results.
	if m.applyDashProbeResult(tuiDashProbeResult{seq: 1, addr: m.snap.dashDialAddr, online: true}, 2) {
		t.Fatal("stale seq result should be ignored")
	}
	if m.applyDashProbeResult(tuiDashProbeResult{seq: 2, addr: "127.0.0.1:9999", online: true}, 2) {
		t.Fatal("mismatched addr result should be ignored")
	}
	if !m.applyDashProbeResult(tuiDashProbeResult{seq: 2, addr: m.snap.dashDialAddr, online: true}, 2) || m.dashStatus != "online" {
		t.Fatalf("expected online after matching probe, got %q", m.dashStatus)
	}
	if !m.applyDashProbeResult(tuiDashProbeResult{seq: 3, addr: m.snap.dashDialAddr, online: false}, 3) || m.dashStatus != "offline" {
		t.Fatalf("expected offline after matching probe, got %q", m.dashStatus)
	}

	// Verify real TCP dial probe against a local ephemeral listener.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	doneAccept := make(chan struct{})
	go func() {
		defer close(doneAccept)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	if !tuiDefaultDashProbe(context.Background(), addr) {
		_ = ln.Close()
		<-doneAccept
		t.Fatalf("expected tuiDefaultDashProbe(%q) = true while listening", addr)
	}
	_ = ln.Close()
	<-doneAccept
	if tuiDefaultDashProbe(context.Background(), addr) {
		t.Fatalf("expected tuiDefaultDashProbe(%q) = false after listener closed", addr)
	}
}

func TestTuiOpenCommandHelperProcess(t *testing.T) {
	if os.Getenv("PR_COORD_TEST_OPEN_HELPER") != "1" {
		return
	}
	fmt.Fprintln(os.Stderr, "no graphical session available")
	os.Exit(3)
}

func TestTuiDashLinkCopilotReviewRegressions(t *testing.T) {
	// 1. Privacy level 1 redacts PR author/branch/agent identifiers embedded in dashboard.url path.
	_, proj := buildRichTuiFixture(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	snap := tuiLoadLocalSnapshot(proj, false, now)
	if len(snap.prs) == 0 {
		t.Fatal("expected PRs in rich fixture")
	}
	author := snap.prs[0].Author
	branch := snap.prs[0].Branch
	if author == "" || branch == "" {
		t.Fatalf("expected author and branch in fixture PR, got author=%q branch=%q", author, branch)
	}
	proj.Cfg.Dashboard.URL = fmt.Sprintf("https://coord-box.tail9876.ts.net:8765/%s/%s", author, branch)

	m := newTuiModel(proj, false, []string{proj.Name}, tuiFlags{tab: "overview", privacy: 1})
	m.snap = tuiLoadLocalSnapshot(proj, false, now)
	m.dashStatus = "online"
	m.openURL = func(u string) error { return nil }
	m.handleKey(tuiKeyEvent{kind: keyChar, ch: 'o'})

	frame := m.renderFrame(140, 36, true)
	assertPRCoordFrameGeometry(t, frame, 140, 36, "privacy1-url-path")
	for _, secret := range []string{"coord-box", "tail9876", author, branch} {
		if strings.Contains(frame, secret) {
			t.Errorf("privacy=1 leaked %q from dashboard URL path:\n%s", secret, stripANSI(frame))
		}
	}

	// 2. Async opener post-Start exit failure reports stderr + exit error via onExit without blocking.
	t.Setenv("PR_COORD_TEST_OPEN_HELPER", "1")
	errCh := make(chan error, 1)
	if err := tuiStartOpenCommand([]string{os.Args[0], "-test.run=^TestTuiOpenCommandHelperProcess$"}, func(err error) {
		errCh <- err
	}); err != nil {
		t.Fatalf("tuiStartOpenCommand Start failed: %v", err)
	}
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "no graphical session available") {
			t.Fatalf("expected stderr detail in async exit error, got %v", err)
		}
		if !m.applyOpenURLResult(err) {
			t.Fatal("applyOpenURLResult should return true for non-nil error")
		}
		if !strings.Contains(m.notice, "open failed: no graphical session available") {
			t.Fatalf("unexpected footer notice: %q", m.notice)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for async opener exit callback")
	}
}
