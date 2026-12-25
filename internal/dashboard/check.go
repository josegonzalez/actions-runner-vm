package dashboard

import (
	"context"
	"errors"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

const (
	// maxCheckWait is how long a configuration check waits for others.
	maxCheckWait = 10 * time.Second
	// maxWaitingChecks limits the checks that wait, since each one keeps its
	// configuration in memory.
	maxWaitingChecks = 4
)

var errBusy = errors.New("another configuration is being checked, try again")

// configChecks checks one configuration at a time, since that can take much
// memory.
type configChecks struct {
	running chan struct{} // Has an element while a check runs
	waiting chan struct{} // Has an element for each check that waits
	wait    time.Duration
	check   func(data []byte, format string) error
}

func newConfigChecks() *configChecks {
	return &configChecks{
		running: make(chan struct{}, 1),
		waiting: make(chan struct{}, maxWaitingChecks),
		wait:    maxCheckWait,
		check:   checkConfig,
	}
}

// run returns errBusy if too many checks wait or if they take too long.
func (c *configChecks) run(ctx context.Context, data []byte, format string) error {
	if !c.start(ctx) {
		return errBusy
	}
	defer func() { <-c.running }()
	return c.check(data, format)
}

// start waits until no other check runs, and reports whether this one can.
func (c *configChecks) start(ctx context.Context) bool {
	select {
	case c.running <- struct{}{}:
		return true
	default:
	}
	select {
	case c.waiting <- struct{}{}:
	default:
		return false
	}
	defer func() { <-c.waiting }()

	ctx, cancel := context.WithTimeout(ctx, c.wait)
	defer cancel()
	select {
	case c.running <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func checkConfig(data []byte, format string) error {
	cfg, err := config.Parse(data, format)
	if err != nil {
		return err
	}
	return cfg.Validate()
}
