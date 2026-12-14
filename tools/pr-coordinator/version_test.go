package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestVersionFlag(t *testing.T) {
	for _, argv := range [][]string{{"--version"}, {"version"}} {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), argv, nil, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("%v exit code %d stderr=%q", argv, code, stderr.String())
		}
		if !strings.HasPrefix(strings.TrimSpace(stdout.String()), "pr-coord ") {
			t.Fatalf("%v unexpected stdout %q", argv, stdout.String())
		}
	}
}
