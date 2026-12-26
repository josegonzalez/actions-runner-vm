package server

import (
	"context"
	"os"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

// reloadFile says which configuration the server uses, and how to read it again.
type reloadFile struct {
	requests <-chan os.Signal
	running  *config.Config
	load     func() (*config.Config, error)
	slow     time.Duration // After this, the log says that reading takes long
}

// ReloadOn makes Run read the configuration again after each signal in requests, once
// the server has started. running is what load returned for the start. It must be called
// before Run.
func (s *Server) ReloadOn(requests <-chan os.Signal, running *config.Config, load func() (*config.Config, error)) {
	s.reload = &reloadFile{requests, running, load, 10 * time.Second}
}

// watchReloads handles the requests to reload until ctx is done.
func (s *Server) watchReloads(ctx context.Context) {
	type result struct {
		cfg *config.Config
		err error
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.reload.requests:
		}
		done := make(chan result, 1)
		go func() {
			cfg, err := s.reload.load()
			done <- result{cfg, err}
		}()
		var r result
		slow := time.After(s.reload.slow)
		for waiting := true; waiting; {
			select {
			case <-ctx.Done(): // Reading a file can take forever, and must not delay the end
				return
			case <-slow:
				s.log.Warn().Dur("after", s.reload.slow).
					Msg("Reading the configuration for a reload takes long, for example since its folder does not answer. No other reload starts before it ends")
			case r = <-done:
				waiting = false
			}
		}
		if r.err != nil {
			s.log.Error().Err(r.err).Msg("Cannot reload the configuration, so the settings stay as they were")
			continue
		}
		s.applyReload(r.cfg)
	}
}

// applyReload changes the settings to those of cfg if none of them needs a restart.
// Otherwise it changes nothing.
func (s *Server) applyReload(cfg *config.Config) {
	changes, restart := config.Compare(s.reload.running, cfg)
	if len(restart) > 0 {
		s.log.Error().Strs("settings", restart).
			Msg("Cannot reload the configuration, since changes of these settings need a restart. All settings stay as they were")
		return
	}
	if len(changes) == 0 {
		s.log.Info().Msg("Reloaded the configuration, nothing changed")
		return
	}

	from, to := s.reload.running.Global.LogLevel, cfg.Global.LogLevel
	if !logging.Quieter(to, from) {
		s.log.SetLevel(to)
	}
	for _, c := range changes {
		s.log.Info().Str("setting", c.Name).Interface("old", c.Old).Interface("new", c.New).Msg("Changed a setting")
	}
	s.log.Info().Int("changed", len(changes)).Msg("Reloaded the configuration")
	s.log.SetLevel(to)

	s.poolMgr.Reload(cfg.Pools)
	s.dispatcher.SetMaxRunners(cfg.Global.MaxConcurrentRunners)
	s.refill.on.Store(cfg.Global.RefillsFast())
	s.retention.Store(&cfg.Logging)
	warnKeepFailed(s.log, cfg)
	s.reload.running = cfg
}
