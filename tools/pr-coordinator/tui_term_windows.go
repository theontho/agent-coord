//go:build windows

package prcoord

import (
	"os"

	winsys "golang.org/x/sys/windows"
)

func tuiIsTTY(f *os.File) bool {
	if f == nil {
		return false
	}
	var mode uint32
	return winsys.GetConsoleMode(winsys.Handle(f.Fd()), &mode) == nil
}

func tuiTermSize(f *os.File) (int, int) {
	if f != nil {
		var info winsys.ConsoleScreenBufferInfo
		if err := winsys.GetConsoleScreenBufferInfo(winsys.Handle(f.Fd()), &info); err == nil {
			w := int(info.Window.Right - info.Window.Left + 1)
			h := int(info.Window.Bottom - info.Window.Top + 1)
			if w > 0 && h > 0 {
				return w, h
			}
		}
	}
	return 100, 30
}

func tuiEnterRaw(in *os.File) (func(), error) {
	inHandle := winsys.Handle(in.Fd())
	var origIn uint32
	if err := winsys.GetConsoleMode(inHandle, &origIn); err != nil {
		return nil, err
	}
	rawIn := (origIn &^ (winsys.ENABLE_ECHO_INPUT | winsys.ENABLE_LINE_INPUT | winsys.ENABLE_PROCESSED_INPUT)) | winsys.ENABLE_VIRTUAL_TERMINAL_INPUT
	if err := winsys.SetConsoleMode(inHandle, rawIn); err != nil {
		return nil, err
	}

	outHandle := winsys.Handle(os.Stdout.Fd())
	var origOut uint32
	hasOut := winsys.GetConsoleMode(outHandle, &origOut) == nil
	if hasOut {
		_ = winsys.SetConsoleMode(outHandle, origOut|winsys.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
	}

	restored := false
	return func() {
		if !restored {
			restored = true
			_ = winsys.SetConsoleMode(inHandle, origIn)
			if hasOut {
				_ = winsys.SetConsoleMode(outHandle, origOut)
			}
		}
	}, nil
}

func tuiWatchResize() (<-chan os.Signal, func()) {
	return make(chan os.Signal), func() {}
}
