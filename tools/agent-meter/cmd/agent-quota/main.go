package main

import (
	"os"

	meter "github.com/theontho/agent-coord/tools/agent-meter"
)

func main() {
	os.Exit(meter.RunQuota(os.Args[1:]))
}
