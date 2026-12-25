package server

import (
	"errors"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// The functions here are the checks of New that arvm doctor also makes. They
// change nothing.

// CheckProviders returns an error if this version of arvm cannot run the pools of
// a configured provider.
func CheckProviders(cfg *config.Config) error {
	if cfg.Gitea.Configured() {
		return errors.New("the configuration has a gitea section, but this version of arvm cannot run Gitea pools yet")
	}
	return nil
}

// CheckUserData returns an error if the user data file of a pool cannot be read.
func CheckUserData(pools []config.PoolConfig) error {
	return checkUserData(pools)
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
