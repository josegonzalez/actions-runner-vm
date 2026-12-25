package dashboard

import (
	"context"
	"errors"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

// maxCheckWait is how long a configuration check waits for another one.
const maxCheckWait = 10 * time.Second

var errBusy = errors.New("another configuration is being checked, try again")

// configChecks checks one configuration at a time, since that can take much
// memory.
type configChecks struct {
	running chan struct{} // Has an element while a check runs
	wait    time.Duration
	check   func(data []byte, format string) error
}

func newConfigChecks() *configChecks {
	return &configChecks{running: make(chan struct{}, 1), wait: maxCheckWait, check: checkConfig}
}

// run returns errBusy if other checks take too long.
func (c *configChecks) run(ctx context.Context, data []byte, format string) error {
	ctx, cancel := context.WithTimeout(ctx, c.wait)
	defer cancel()
	select {
	case c.running <- struct{}{}:
	case <-ctx.Done():
		return errBusy
	}
	defer func() { <-c.running }()
	return c.check(data, format)
}

func checkConfig(data []byte, format string) error {
	cfg, err := config.Parse(data, format)
	if err != nil {
		return err
	}
	return cfg.Validate()
}
