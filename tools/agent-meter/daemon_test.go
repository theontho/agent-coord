package meter

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEntrypointsHelpAndVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func([]string) int
		want string
	}{
		{"agent-meter", RunMeter, "agent-meter"},
		{"agent-quota", RunQuota, "agent-quota"},
		{"agent-top", RunTop, "agent-top"},
	} {
		outBuf, _ := captureOutput(t)
		assertEq(t, tc.fn([]string{"--version"}), 0, tc.name+" --version")
		if !strings.HasPrefix(strings.TrimSpace(outBuf.String()), tc.want+" ") {
			t.Fatalf("%s --version = %q", tc.name, outBuf.String())
		}
		outBuf.Reset()
		assertEq(t, tc.fn([]string{"--help"}), 0, tc.name+" --help")
		if !strings.Contains(outBuf.String(), tc.want) {
			t.Fatalf("%s --help missing %q", tc.name, tc.want)
		}
	}
}

func TestServeUnixJSONRoundTripAndHijackGuard(t *testing.T) {
	if windows {
		t.Skip("Unix socket")
	}
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "meter.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serveUnixJSON(ctx, sock, func(req map[string]any) map[string]any {
			return map[string]any{"ok": true, "echo": str(req["op"])}
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	var conn net.Conn
	var err error
	for time.Now().Before(deadline) {
		conn, err = net.DialTimeout("unix", sock, 200*time.Millisecond)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		cancel()
		t.Fatalf("daemon never listened: %v", err)
	}
	_, _ = conn.Write([]byte(`{"op":"ping"}` + "\n"))
	line, err := bufio.NewReader(conn).ReadString('\n')
	_ = conn.Close()
	if err != nil {
		cancel()
		t.Fatalf("read reply: %v", err)
	}
	var rep map[string]any
	if err := json.Unmarshal([]byte(line), &rep); err != nil || rep["echo"] != "ping" {
		cancel()
		t.Fatalf("unexpected reply: %q (%v)", line, err)
	}

	// Second daemon on same socket must refuse to hijack it.
	if err := serveUnixJSON(ctx, sock, func(map[string]any) map[string]any { return nil }); err == nil || !strings.Contains(err.Error(), "already listening") {
		cancel()
		t.Fatalf("expected hijack guard error, got %v", err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serveUnixJSON exited with %v", err)
	}
}
