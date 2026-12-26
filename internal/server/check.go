package server

import (
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// The functions here are the checks of New that arvm doctor also makes. They
// change nothing.

// CheckFiles returns an error if the user data file or the setup script of a pool
// cannot be used.
func CheckFiles(backends []config.BackendConfig, pools []config.PoolConfig) error {
	return checkFiles(backends, pools)
}

// ChangedServerError means that the runners in the database belong to another
// GitHub server than the configured one.
type ChangedServerError string

func (e ChangedServerError) Error() string { return string(e) }

// CheckGitHubServer returns a ChangedServerError if the runners in s belong to another GitHub
// server than the configured one, or another error if what New needs to know about an earlier
// server cannot be read. s can be open for reading only.
func CheckGitHubServer(cfg config.GitHubConfig, s *store.Store) error {
	if err := checkGitHubServer(cfg, s); err != nil {
		return err
	}
	lastOld, err := lastOldJob(cfg, s)
	if err != nil {
		return err
	}
	_, err = runURLs(cfg, lastOld)
	return err
}
