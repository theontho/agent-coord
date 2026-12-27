//go:build integration

package prcoord

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The real binary serves the dashboard on an ephemeral port.
func TestDashboardBinaryServesPages(t *testing.T) {
	t.Parallel()
	c := NewIntegrationFixture(t)
	agentsDashboardData(c)
	server := c.Background("dashboard", "--port", "0")
	var url string
	c.WaitUntil(func() bool {
		out, _ := server.Output()
		line, _, ok := strings.Cut(out, "\n")
		url, _ = strings.CutPrefix(line, "Dashboard: ")
		return ok
	})
	for _, path := range []string{"/", "/lifecycle", "/tests", "/efficiency", "/state.json"} {
		client := http.Client{Timeout: 30 * time.Second}
		resp, err := client.Get(url + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(body) == 0 {
			t.Fatalf("%s: %d %q", path, resp.StatusCode, body)
		}
	}
	server.Terminate()
	if _, _, _, ok := server.Wait(15 * time.Second); !ok {
		t.Fatal("dashboard did not stop")
	}
}
