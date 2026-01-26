// Package main is the entry point for the arvmctl CLI tool.
package main

import (
	"os"

	"github.com/josegonzalez/actions-runner-vm/internal/cmd/arvmctl"
)

func main() {
	if err := arvmctl.Execute(); err != nil {
		os.Exit(1)
	}
}
