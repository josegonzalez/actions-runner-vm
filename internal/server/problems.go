package server

import (
	"fmt"
	"slices"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/notify"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
)

const (
	// problemAfter is how long a problem lasts before it is reported. Shorter ones are
	// over before someone could look at them.
	problemAfter = 10 * time.Minute
	// minFailures is how often in a row runners of a pool must have failed as well.
	minFailures = 3
)

// answers says when a provider last answered a request for jobs.
type answers struct {
	provider string
	title    string
	last     func() (last time.Time, ok bool) // Not ok if there are no requests
	limit    time.Duration                    // How old it can be without a problem
}

// problems returns the state of all that can keep jobs from running and needs a person:
// the providers, the backends and the pools. started is when the server started.
func (s *Server) problems(started, now time.Time) []notify.Status {
	var statuses []notify.Status
	silent, limits := map[string]bool{}, map[string]time.Duration{}
	for _, a := range s.answers {
		limits[a.provider] = a.limit
		last, ok := a.last()
		if !ok {
			continue
		}
		status := notify.Status{Key: "provider " + a.provider, Ends: a.title + " answers requests for jobs again."}
		since := last
		if since.Before(started) {
			since = started
		}
		if age := now.Sub(since); age >= a.limit {
			silent[a.provider] = true
			status.State = notify.Fails
			status.Begins = fmt.Sprintf("%s has not answered requests for jobs for %s.", a.title, minutes(age))
		} else if !last.IsZero() {
			status.State = notify.Works
		}
		statuses = append(statuses, status)
	}

	pools := s.poolMgr.Snapshot()
	_, paused := s.poolMgr.Paused()
	statuses = append(statuses, backendProblems(pools, paused, now.Sub(started))...)
	for _, p := range pools {
		statuses = append(statuses, s.poolProblem(p, paused, silent[p.Config.Provider], limits[p.Config.Provider], now))
	}
	return statuses
}

// backendProblems returns the states of the backends that enabled pools use. They are only
// checked until they work once. After that, the runners on them fail.
func backendProblems(pools []pool.Pool, paused bool, running time.Duration) []notify.Status {
	using, available := map[string]int{}, map[string]bool{}
	var names []string
	for _, p := range pools {
		name := p.Config.Backend
		if !p.Enabled {
			continue
		}
		if using[name] == 0 {
			names = append(names, name)
		}
		using[name]++
		available[name] = p.Available
	}
	slices.Sort(names)

	var statuses []notify.Status
	for _, name := range names {
		title := "Backend " + notify.Name(name)
		status := notify.Status{Key: "backend " + name, Ends: title + ": available again."}
		switch {
		case paused:
			status.State = notify.Ignored
		case available[name]:
			status.State = notify.Works
		case running >= problemAfter:
			without := fmt.Sprintf("%d pools get", using[name])
			if using[name] == 1 {
				without = "1 pool gets"
			}
			status.State = notify.Fails
			status.Begins = fmt.Sprintf("%s: not available for %s. %s no runners.", title, minutes(running), without)
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// poolProblem returns the state of a pool. silent is whether its provider does not answer.
// Its runners can fail because of that alone, since they have to be registered. So they
// must fail for at least the provider's limit, or its problem would come second.
//
// The time between the first and the last failure counts, since nothing is known about the
// time after that. While runners are wanted, there is an attempt every few minutes.
func (s *Server) poolProblem(p pool.Pool, paused, silent bool, limit time.Duration, now time.Time) notify.Status {
	title := "Pool " + notify.Name(p.Config.Name)
	status := notify.Status{Key: "pool " + p.Config.Name, Ends: title + ": runners start again."}
	ignored := paused || !p.Enabled
	if ignored || silent {
		// What comes after that begins anew
		s.poolMgr.ForgetFailures(p.Config.Name)
	}
	a := s.poolMgr.Attempts(p.Config.Name)
	switch {
	case ignored:
		status.State = notify.Ignored
	case a.Works:
		status.State = notify.Works
	case a.Failures >= minFailures && a.Last.Sub(a.First) >= limit && now.Sub(a.Last) < pool.StaleFailures:
		status.State = notify.Fails
		status.Begins = fmt.Sprintf("%s: runners fail to start (%d times in a row). See: arvmctl runner logs %s", title, a.Failures, a.Runner)
	default:
		status.Quiet = a.Last
	}
	return status
}

// minutes returns a duration for people, which is at least some minutes long.
func minutes(d time.Duration) string { return fmt.Sprintf("%d minutes", int(d.Minutes())) }
