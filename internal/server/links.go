package server

import (
	"fmt"
	"strconv"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// settingLastOldJob is the key of the ID of the last job in the database that
// belongs to an earlier GitHub server.
const settingLastOldJob = "github_server_last_old_job"

// runURLs returns a function for the address of a job's run, which is empty if
// there is none. Jobs of an earlier server have none, since the same address at
// the configured server could be another run.
func runURLs(cfg config.GitHubConfig, s *store.Store) (func(*store.Job) string, error) {
	lastOld, err := lastOldJob(cfg, s)
	if err != nil {
		return nil, err
	}
	runURL, err := github.RunURLs(cfg)
	if err != nil {
		return nil, err
	}
	return func(j *store.Job) string {
		if j.ID <= lastOld {
			return ""
		}
		return runURL(j)
	}, nil
}

// lastOldJob returns the ID of the last job of an earlier GitHub server, or 0.
// If the server has changed since the last start, these are all jobs so far.
func lastOldJob(cfg config.GitHubConfig, s *store.Store) (int64, error) {
	server, err := cfg.Server()
	if err != nil {
		return 0, err
	}
	stored, found, err := s.GetSetting(store.SettingGitHubServer)
	if err != nil {
		return 0, fmt.Errorf("failed to read the GitHub server from the database: %w", err)
	}
	var last int64
	if found && stored != server {
		if err := s.DB().QueryRow(`SELECT COALESCE(MAX(id), 0) FROM jobs`).Scan(&last); err != nil {
			return 0, fmt.Errorf("failed to find the last job of %s: %w", stored, err)
		}
		return last, nil
	}
	value, found, err := s.GetSetting(settingLastOldJob)
	if err != nil {
		return 0, fmt.Errorf("failed to read the last job of the earlier GitHub server: %w", err)
	}
	if !found {
		return 0, nil
	}
	if last, err = strconv.ParseInt(value, 10, 64); err != nil {
		return 0, fmt.Errorf("the database has an invalid last job of the earlier GitHub server: %w", err)
	}
	return last, nil
}

// saveLastOldJob remembers which jobs belong to an earlier GitHub server. It must
// be called before the configured server is saved.
func saveLastOldJob(cfg config.GitHubConfig, s *store.Store) error {
	last, err := lastOldJob(cfg, s)
	if err != nil {
		return err
	}
	if err := s.SetSetting(settingLastOldJob, strconv.FormatInt(last, 10)); err != nil {
		return fmt.Errorf("failed to save the last job of the earlier GitHub server: %w", err)
	}
	return nil
}
