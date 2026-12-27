package server

import (
	"context"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// workingBackends returns the backends that can be used now, by name.
func workingBackends(coord *backend.Coordinator) map[string]types.Backend {
	backends := make(map[string]types.Backend)
	for _, name := range coord.List() {
		if b, err := coord.Get(name); err == nil {
			backends[name] = b
		}
	}
	return backends
}

// warnLeftovers logs a warning if this server created instances that no runner has. It
// deletes none, since a mistake could stop a job. It also warns about backends that it
// cannot search, except for those that are known not to work.
func (s *Server) warnLeftovers(ctx context.Context) {
	if s.serverID == "" || s.leftoverBackends == nil {
		return
	}
	backends := s.leftoverBackends()
	warned := make(map[string]bool)
	first := s.ownLeftovers(ctx, backends, warned)
	if len(first) == 0 {
		return
	}
	// A runner can come and go while the backends are asked, so its instance must be there
	// both times
	var names []string
	second := s.ownLeftovers(ctx, backends, warned)
	for _, name := range first {
		for _, again := range second {
			if name == again {
				names = append(names, name.instance)
			}
		}
	}
	if len(names) > 0 {
		s.log.Warn().Strs("instances", names).Msg("This server created instances that no runner has. Run arvm instance prune to delete them")
	}
}

type leftover struct{ backend, instance, id string }

// ownLeftovers logs a failure for each backend that is not in warned yet.
func (s *Server) ownLeftovers(ctx context.Context, backends map[string]types.Backend, warned map[string]bool) []leftover {
	found, failed, err := runner.FindLeftovers(ctx, s.store, backends, s.serverID)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		s.log.Warn().Err(err).Msg("Failed to look for leftover instances")
	}
	for name, err := range failed {
		if !warned[name] {
			s.log.Warn().Err(err).Str("backend", name).Msg("Failed to look for leftover instances")
		}
		warned[name] = true
	}
	var own []leftover
	for _, l := range found {
		if l.Kind == runner.LeftoverOwn {
			own = append(own, leftover{l.Backend, l.Name, l.ID})
		}
	}
	return own
}
