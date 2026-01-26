// Package main is the entry point for the arvm daemon.
package main

import (
	"os"

	"github.com/josegonzalez/actions-runner-vm/internal/cmd/arvm"
)

func main() {
	if err := arvm.Execute(); err != nil {
		os.Exit(1)
	}
}
