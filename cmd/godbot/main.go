package main

import (
	"os"

	"github.com/renjiegod/godbot/internal/app"
)

// Release builds set version with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	os.Exit(app.Run(os.Args[1:], version, os.Stdout, os.Stderr))
}
