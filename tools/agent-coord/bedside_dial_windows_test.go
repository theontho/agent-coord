//go:build windows

package main

import (
	"errors"
	"os"
	"runtime"
	"testing"
	"time"

	win "golang.org/x/sys/windows"
)

func createTestNamedPipe(t *testing.T, name string) win.Handle {
	t.Helper()
	p16, err := win.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	h, err := win.CreateNamedPipe(
		p16,
		win.PIPE_ACCESS_DUPLEX|win.FILE_FLAG_OVERLAPPED,
		win.PIPE_TYPE_BYTE|win.PIPE_READMODE_BYTE|win.PIPE_WAIT,
		1,
		4096,
		4096,
		0,
		nil,
	)
	if err != nil {
		t.Fatalf("CreateNamedPipe(%s): %v", name, err)
	}
	t.Cleanup(func() { _ = win.CloseHandle(h) })
	return h
}

func TestWinPipeConnDeadlineAndClose(t *testing.T) {
	pipeName := `\\.\pipe\agent-coord-test-` + itoa(os.Getpid()) + `-` + itoa(int(time.Now().UnixNano()&0xffff))
	srv := createTestNamedPipe(t, pipeName)
	connectEv, err := win.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	defer func() { _ = win.CloseHandle(connectEv) }()

	ov := &win.Overlapped{HEvent: connectEv}
	var pinner runtime.Pinner
	pinner.Pin(ov)

	pending := false
	switch err := win.ConnectNamedPipe(srv, ov); {
	case err == nil, errors.Is(err, win.ERROR_PIPE_CONNECTED):
	case errors.Is(err, win.ERROR_IO_PENDING):
		pending = true
	default:
		pinner.Unpin()
		t.Fatalf("ConnectNamedPipe: %v", err)
	}
	defer func() {
		if pending {
			_ = win.CancelIoEx(srv, ov)
			var transferred uint32
			_ = win.GetOverlappedResult(srv, ov, &transferred, true)
			pending = false
		}
		pinner.Unpin()
	}()

	conn, err := openNamedPipe(pipeName)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	if pending {
		ev, waitErr := win.WaitForSingleObject(connectEv, 2000)
		if waitErr != nil || ev != win.WAIT_OBJECT_0 {
			t.Fatalf("WaitForSingleObject(connectEv) = (%v, %v)", ev, waitErr)
		}
		pending = false
		var transferred uint32
		if err := win.GetOverlappedResult(srv, ov, &transferred, false); err != nil && !errors.Is(err, win.ERROR_PIPE_CONNECTED) {
			t.Fatalf("GetOverlappedResult(ConnectNamedPipe): %v", err)
		}
	}

	if err := conn.SetDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	start := time.Now()
	_, err = conn.Read(buf)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read after deadline = %v, want os.ErrDeadlineExceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("Read took too long to time out: %v", time.Since(start))
	}

	if err := conn.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, rerr := conn.Read(buf)
		done <- rerr
	}()
	time.Sleep(25 * time.Millisecond)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case rerr := <-done:
		if !errors.Is(rerr, os.ErrClosed) {
			t.Fatalf("Read after Close = %v, want os.ErrClosed", rerr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not unblock pending Read")
	}
}
