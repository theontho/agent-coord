//go:build windows

package meter

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"

	win "golang.org/x/sys/windows"
)

func TestWinPipeConnSetDeadlineEnforced(t *testing.T) {
	pipePath := fmt.Sprintf(`\\.\pipe\agent-meter-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	p16, err := syscall.UTF16PtrFromString(pipePath)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := win.CreateNamedPipe(
		p16,
		win.PIPE_ACCESS_DUPLEX|win.FILE_FLAG_OVERLAPPED,
		win.PIPE_TYPE_BYTE|win.PIPE_READMODE_BYTE|win.PIPE_WAIT,
		1, 4096, 4096, 0, nil,
	)
	if err != nil {
		t.Fatalf("CreateNamedPipe: %v", err)
	}
	defer func() { _ = win.CloseHandle(srv) }()

	ev, err := win.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	defer func() { _ = win.CloseHandle(ev) }()

	ov := &win.Overlapped{HEvent: ev}
	var pinner runtime.Pinner
	pinner.Pin(ov)
	defer pinner.Unpin()

	pending := false
	defer func() {
		if pending {
			_ = win.CancelIoEx(srv, ov)
			var n uint32
			_ = win.GetOverlappedResult(srv, ov, &n, true)
		}
	}()

	err = win.ConnectNamedPipe(srv, ov)
	switch {
	case err == nil, errors.Is(err, win.ERROR_PIPE_CONNECTED):
	case errors.Is(err, win.ERROR_IO_PENDING):
		pending = true
	default:
		t.Fatalf("ConnectNamedPipe: %v", err)
	}

	conn, err := openNamedPipe(pipePath)
	if err != nil {
		t.Fatalf("openNamedPipe: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if pending {
		waitRes, waitErr := win.WaitForSingleObject(ev, 5000)
		if waitRes != win.WAIT_OBJECT_0 {
			t.Fatalf("WaitForSingleObject(ConnectNamedPipe): res=%d err=%v", waitRes, waitErr)
		}
		var n uint32
		if err := win.GetOverlappedResult(srv, ov, &n, false); err != nil && !errors.Is(err, win.ERROR_PIPE_CONNECTED) {
			t.Fatalf("GetOverlappedResult(ConnectNamedPipe): %v", err)
		}
		pending = false
	}

	if err := conn.SetDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
		t.Fatalf("SetDeadline: %v", err)
	}
	var buf [16]byte
	_, err = conn.Read(buf[:])
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected os.ErrDeadlineExceeded from stalled pipe read, got %v", err)
	}
}
