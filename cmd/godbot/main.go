package main

import (
	"os"

	"github.com/renjiegod/godbot/internal/app"
)

// Release builds set version with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	args := os.Args[1:]
	if code, handled := runGraphicalComputer(args, os.Stderr); handled {
		os.Exit(code)
	}
	os.Exit(app.Run(args, version, os.Stdout, os.Stderr))
}
