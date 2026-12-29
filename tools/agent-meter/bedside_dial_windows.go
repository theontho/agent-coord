//go:build windows

package meter

import (
	"context"
	"os"
	"os/user"
	"strings"
	"time"

	win "golang.org/x/sys/windows"
)

const bedsidePipePrefix = `\\.\pipe\`

func bedsidePipeName(addr string) string {
	if len(addr) >= len(bedsidePipePrefix) && strings.EqualFold(addr[:len(bedsidePipePrefix)], bedsidePipePrefix) {
		return addr
	}
	var b strings.Builder
	b.WriteString(bedsidePipePrefix)
	b.WriteString("bedside-")
	n := 0
	for _, r := range addr {
		if n >= 200 {
			break
		}
		switch r {
		case '\\', '/', ':':
			b.WriteByte('-')
		default:
			b.WriteRune(r)
		}
		n++
	}
	return b.String()
}

func bedsideSocketCandidates(override string) []string {
	if v := strings.TrimSpace(override); v != "" {
		return []string{bedsidePipeName(v)}
	}
	if v := strings.TrimSpace(os.Getenv("BEDSIDE_SOCKET")); v != "" {
		return []string{bedsidePipeName(v)}
	}
	var out []string
	if u, err := user.Current(); err == nil && strings.TrimSpace(u.Uid) != "" {
		out = append(out, bedsidePipePrefix+"bedside-"+strings.TrimSpace(u.Uid))
	}
	if name := strings.TrimSpace(os.Getenv("USERNAME")); name != "" {
		cand := bedsidePipePrefix + "bedside-" + name
		if !contains(out, cand) {
			out = append(out, cand)
		}
	}
	return out
}

type winPipeConn struct {
	f *os.File
}

func (w *winPipeConn) Read(p []byte) (int, error)    { return w.f.Read(p) }
func (w *winPipeConn) Write(p []byte) (int, error)   { return w.f.Write(p) }
func (w *winPipeConn) Close() error                  { return w.f.Close() }
func (w *winPipeConn) SetDeadline(t time.Time) error { return w.f.SetDeadline(t) }

func openNamedPipe(path string) (bedsideConn, error) {
	f, err := os.OpenFile(path, os.O_RDWR|win.O_FILE_FLAG_OVERLAPPED, 0o600)
	if err != nil {
		return nil, err
	}
	return &winPipeConn{f: f}, nil
}

func dialBedsideLocal(ctx context.Context, addr string) (bedsideConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cands := bedsideSocketCandidates(addr)
	var lastErr error
	for _, p := range cands {
		conn, err := openNamedPipe(p)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = os.ErrNotExist
	}
	return nil, lastErr
}
