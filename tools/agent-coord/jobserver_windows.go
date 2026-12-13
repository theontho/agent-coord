//go:build windows

package main

import "errors"

// make on Windows uses a named semaphore, not a FIFO: not served yet.
type jobserver struct{}

func startJobserver(string, float64) (*jobserver, error) {
	return nil, errors.New("not supported on Windows")
}

func (j *jobserver) Path() string   { return "" }
func (j *jobserver) Resize(float64) {}
func (j *jobserver) Follow(string)  {}
func (j *jobserver) Close()         {}

const jobserverSupported = false

func (j *jobserver) state() jobserverAccount { return jobserverAccount{} }
