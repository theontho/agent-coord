//go:build windows

package main

import "os"

// No stop/continue signals on Windows: leases there are never paused.
var sigStop, sigCont os.Signal
