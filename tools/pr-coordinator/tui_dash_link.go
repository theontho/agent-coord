package prcoord

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const tuiDashProbeTimeout = 150 * time.Millisecond

// tuiOpenURLFn is the default synchronous browser opener used by headless mode.
// Tests may replace it or set tuiModel.openURL directly.
var tuiOpenURLFn = tuiDefaultOpenURL

// tuiOpenURLAsyncFn launches the browser opener and reports asynchronous exit
// failures via onExit without blocking the TUI event loop.
var tuiOpenURLAsyncFn = tuiStartOpenURL

// tuiDashProbeFn is the default TCP reachability probe used by newTuiModel.
// Tests may replace it or set tuiModel.dashProbe directly.
var tuiDashProbeFn = tuiDefaultDashProbe

type tuiDashProbeResult struct {
	seq    int
	addr   string
	online bool
}

// tuiNormalizeBindHost converts wildcard listen hosts ("", "0.0.0.0", "*",
// "::", "[::]") into a reachable loopback host for display and probing.
func tuiNormalizeBindHost(host string) string {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	switch h {
	case "", "0.0.0.0", "*":
		return "127.0.0.1"
	case "::":
		return "::1"
	default:
		return h
	}
}

// tuiIsSafeHTTPURL reports whether raw is a printable http:// or https:// URL
// with a non-empty host and no whitespace or control characters.
func tuiIsSafeHTTPURL(raw string) bool {
	if raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return false
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return u.Host != "" && u.Hostname() != ""
}

// tuiDeriveDashboardURL returns the user-facing Web Dashboard URL and TCP
// host:port dial target for proj. Returns ("", "") when no project config is
// present or no static port/URL is configured.
func tuiDeriveDashboardURL(proj *Project, noConfig bool) (dashURL, dialAddr string) {
	if noConfig || proj == nil || proj.Cfg == nil {
		return "", ""
	}
	d := proj.Cfg.Dashboard
	if raw := strings.TrimSpace(d.URL); raw != "" {
		return tuiNormalizeDashboardURL(raw, 0)
	}
	if d.Port <= 0 {
		return "", ""
	}
	host := strings.TrimSpace(d.Host)
	if strings.HasPrefix(host, "http://") || strings.HasPrefix(host, "https://") {
		return tuiNormalizeDashboardURL(host, d.Port)
	}
	h := tuiNormalizeBindHost(host)
	addr := net.JoinHostPort(h, strconv.Itoa(d.Port))
	u := "http://" + addr
	if !tuiIsSafeHTTPURL(u) {
		return "", ""
	}
	return u, addr
}

func tuiNormalizeDashboardURL(raw string, fallbackPort int) (dashURL, dialAddr string) {
	if !tuiIsSafeHTTPURL(raw) {
		return "", ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", ""
	}
	origHost := u.Hostname()
	h := tuiNormalizeBindHost(origHost)
	port := u.Port()
	if port == "" && fallbackPort > 0 {
		port = strconv.Itoa(fallbackPort)
	}
	if h != origHost || (port != "" && u.Port() == "") {
		if port != "" {
			u.Host = net.JoinHostPort(h, port)
		} else if strings.Contains(h, ":") {
			u.Host = "[" + h + "]"
		} else {
			u.Host = h
		}
	}
	outURL := u.String()
	if !tuiIsSafeHTTPURL(outURL) {
		return "", ""
	}
	dialPort := port
	if dialPort == "" {
		if u.Scheme == "https" {
			dialPort = "443"
		} else {
			dialPort = "80"
		}
	}
	return outURL, net.JoinHostPort(h, dialPort)
}

// tuiHyperlink wraps display in an OSC 8 terminal hyperlink targeting rawURL
// when emitOSC8 is true and rawURL is a safe http(s) URL.
func tuiHyperlink(rawURL, display string, emitOSC8 bool) string {
	if !emitOSC8 || display == "" || !tuiIsSafeHTTPURL(rawURL) {
		return display
	}
	return "\x1b]8;;" + rawURL + "\x1b\\" + display + "\x1b]8;;\x1b\\"
}

// tuiScanOSC8 checks whether s[i:] begins with a renderer-generated OSC 8
// hyperlink sequence terminated by ST (\x1b\\): either an open sequence with a
// safe http(s) URI or a close sequence (\x1b]8;;\x1b\\).
func tuiScanOSC8(s string, i int) (next int, isOpen bool, ok bool) {
	const prefix = "\x1b]8;"
	if i+len(prefix) >= len(s) || !strings.HasPrefix(s[i:], prefix) {
		return i, false, false
	}
	j := i + len(prefix)
	// Scan optional params up to the second ';'.
	for j < len(s) && s[j] != ';' {
		if s[j] <= 0x20 || s[j] >= 0x7f {
			return i, false, false
		}
		j++
	}
	if j >= len(s) || s[j] != ';' {
		return i, false, false
	}
	uriStart := j + 1
	// Find ST (\x1b\\).
	stIdx := -1
	for k := uriStart; k+1 < len(s); k++ {
		if s[k] == 0x1b && s[k+1] == '\\' {
			stIdx = k
			break
		}
		if s[k] <= 0x20 || s[k] >= 0x7f {
			return i, false, false
		}
	}
	if stIdx < 0 {
		return i, false, false
	}
	uri := s[uriStart:stIdx]
	if uri == "" {
		return stIdx + 2, false, true
	}
	if !tuiIsSafeHTTPURL(uri) {
		return i, false, false
	}
	return stIdx + 2, true, true
}

// tuiBrowserCommand returns the OS-appropriate argv to open rawURL in the
// user's default browser.
func tuiBrowserCommand(goos, rawURL string) ([]string, error) {
	if !tuiIsSafeHTTPURL(rawURL) {
		return nil, fmt.Errorf("unsafe dashboard URL")
	}
	switch goos {
	case "darwin":
		return []string{"open", rawURL}, nil
	case "windows":
		return []string{"rundll32", "url.dll,FileProtocolHandler", rawURL}, nil
	default:
		return []string{"xdg-open", rawURL}, nil
	}
}

type tuiLimitedBuf struct {
	buf bytes.Buffer
	max int
}

func (w *tuiLimitedBuf) Write(p []byte) (int, error) {
	origLen := len(p)
	rem := w.max - w.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = w.buf.Write(p)
	}
	return origLen, nil
}

// tuiDefaultOpenURL launches the OS default browser asynchronously so the TUI
// event loop is never blocked.
func tuiDefaultOpenURL(rawURL string) error {
	return tuiStartOpenURL(rawURL, nil)
}

// tuiStartOpenURL starts the OS browser opener for rawURL without blocking and,
// when onExit is non-nil, invokes it with any non-zero exit error (including
// bounded stderr output) once the opener process terminates.
func tuiStartOpenURL(rawURL string, onExit func(error)) error {
	argv, err := tuiBrowserCommand(runtime.GOOS, rawURL)
	if err != nil {
		return err
	}
	return tuiStartOpenCommand(argv, onExit)
}

func tuiStartOpenCommand(argv []string, onExit func(error)) error {
	if len(argv) == 0 {
		return fmt.Errorf("empty browser command")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = nil
	cmd.Stdout = io.Discard
	stderr := &tuiLimitedBuf{max: 256}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		err := cmd.Wait()
		if err != nil && onExit != nil {
			if msg := strings.TrimSpace(tuiSanitizeText(stderr.buf.String())); msg != "" {
				onExit(fmt.Errorf("%s (%w)", msg, err))
				return
			}
			onExit(err)
		}
	}()
	return nil
}

// tuiDefaultDashProbe performs a fast, bounded TCP connect check against addr.
func tuiDefaultDashProbe(ctx context.Context, addr string) bool {
	if addr == "" {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, tuiDashProbeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{Timeout: tuiDashProbeTimeout}).DialContext(pctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// tuiFormatDashLine formats the Web Dashboard row for 1:Overview's Project
// Status box, fitting cleanly at both wide and narrow widths while emitting
// OSC 8 hyperlinks only when emitOSC8 is true.
func tuiFormatDashLine(dashURL, status string, width int, compact, emitOSC8 bool, pal tuiPalette) string {
	innerW := max(16, width-2)

	var prefix, suffix string
	if compact {
		prefix = " " + pal.dim + "Web:" + pal.reset + " "
		switch status {
		case "online":
			suffix = " " + pal.green + "● on" + pal.reset
		case "offline":
			suffix = " " + pal.red + "○ off" + pal.reset
		case "checking":
			suffix = " " + pal.yellow + "◌ …" + pal.reset
		default:
			suffix = " " + pal.dim + "o:open" + pal.reset
		}
	} else {
		prefix = " " + pal.dim + "Web Dash:" + pal.reset + " "
		switch status {
		case "online":
			suffix = "  " + pal.green + "(online" + pal.reset + pal.dim + " · o:open)" + pal.reset
		case "offline":
			fullOff := "  " + pal.red + "(offline" + pal.reset + pal.dim + " · run: pr-coord dashboard)" + pal.reset
			shortOff := "  " + pal.red + "(offline" + pal.reset + pal.dim + " · o:open)" + pal.reset
			if tuiVisibleWidth(prefix)+tuiStringWidth(dashURL)+tuiVisibleWidth(fullOff)+1 <= innerW {
				suffix = fullOff
			} else {
				suffix = shortOff
			}
		case "checking":
			suffix = "  " + pal.yellow + "(checking...)" + pal.reset
		default:
			suffix = "  " + pal.dim + "(configured · o:open)" + pal.reset
		}
	}

	prefixW := tuiVisibleWidth(prefix)
	suffixW := tuiVisibleWidth(suffix)
	maxURLW := innerW - prefixW - suffixW - 1
	if maxURLW < 10 {
		// Drop verbose suffix on ultra-narrow viewports so URL remains legible.
		suffix = ""
		maxURLW = max(8, innerW-prefixW-1)
	}
	dispURL := truncateRunes(dashURL, maxURLW)
	linked := pal.cyan + tuiHyperlink(dashURL, dispURL, emitOSC8) + pal.reset
	return prefix + linked + suffix
}
