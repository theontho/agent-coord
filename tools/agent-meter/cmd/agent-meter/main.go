package main

import (
	"os"

	meter "github.com/theontho/agent-coord/tools/agent-meter"
)

func main() {
	os.Exit(meter.RunByProgName(os.Args[0], os.Args[1:]))
}
