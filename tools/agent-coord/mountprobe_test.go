package main

import (
	"testing"
	"time"
)

func TestAHungMountDoesNotBlock(t *testing.T) {
	setConst(t, &MountTimeout, 100*time.Millisecond)
	release := make(chan struct{})
	p := newMountProbe(func(mount string) int64 {
		if mount == "/hung" {
			<-release
		}
		return 7
	})
	assertEq(t, p.free("/ok"), int64(7))
	began := time.Now()
	for range 5 {
		assertEq(t, p.free("/hung"), int64(0))
	}
	if took := time.Since(began); took > 3*MountTimeout {
		t.Fatalf("waited %v", took)
	}
	close(release)
	for deadline := time.Now().Add(5 * time.Second); p.free("/hung") != 7; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("never recovered")
		}
	}
	hang := make(chan struct{})
	defer close(hang)
	assertEq(t, boundedMountOf(func(string) string { <-hang; return "/" })("/x"), "")
}
