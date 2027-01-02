package orbstack

import (
	"context"
	"os"
	"path/filepath"

	"github.com/josegonzalez/actions-runner-vm/internal/diskspace"
)

// dataDir is where Orbstack keeps the disks of all machines, below the home directory.
const dataDir = "Library/Group Containers/HUAQ24HBR6.dev.orbstack/data"

// FreeDisk returns how many bytes are free on the disk that holds the machines, and the
// directory that it looked at.
func (b *Backend) FreeDisk(_ context.Context) (uint64, string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return 0, "", err
	}
	return FreeDisk(home, diskspace.Free)
}

// FreeDisk returns the free bytes of Orbstack's data directory below home, and that
// directory. If it is missing or cannot be read, for example since macOS protects it,
// it returns those of home, which is on the same disk unless Orbstack's data was
// moved.
func FreeDisk(home string, free func(dir string) (uint64, error)) (uint64, string, error) {
	dir := filepath.Join(home, dataDir)
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		if n, err := free(dir); err == nil {
			return n, dir, nil
		}
	}
	n, err := free(home)
	return n, home, err
}
