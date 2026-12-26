package runner

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// checksumRetry is the shortest time between two attempts to look up checksums. GitHub
// allows 60 requests per hour and address without a login.
const checksumRetry = 5 * time.Minute

// checksumLimit limits a lookup, which runners wait for even if they need no download.
const checksumLimit = 10 * time.Second

// checksums knows the checksums of the Actions runner, for the version that is installed.
type checksums struct {
	mu       sync.Mutex
	known    map[string]string // By architecture, or nil
	running  chan struct{}     // Closed at the end of a lookup, or nil
	failedAt time.Time
	warned   bool // That lookups fail
}

// runnerChecksums returns the checksums as the fourth argument of installScript, which is
// empty while they are not known. Only the first runner looks them up, and the others wait
// for that. The lookup does not end with the runner that needed it. The caller is tracked
// by the wait group.
func (m *Manager) runnerChecksums(ctx context.Context) (string, error) {
	c := &m.checksums
	c.mu.Lock()
	if c.known == nil && c.running == nil && m.lookUpChecksums != nil &&
		(c.failedAt.IsZero() || m.now().Sub(c.failedAt) >= checksumRetry) {
		c.running = make(chan struct{})
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.askForChecksums(m.ctx)
		}()
	}
	running := c.running
	c.mu.Unlock()

	if running != nil {
		select {
		case <-running:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var args []string
	for _, arch := range slices.Sorted(maps.Keys(c.known)) {
		args = append(args, arch+":"+c.known[arch])
	}
	return strings.Join(args, " "), nil
}

func (m *Manager) askForChecksums(ctx context.Context) {
	limited, cancel := context.WithTimeout(ctx, checksumLimit)
	defer cancel()
	known, err := m.lookUpChecksums(limited, m.runnerVersion)
	if err == nil && len(known) == 0 {
		err = errors.New("GitHub named no builds") // Would skip the check
	}

	c := &m.checksums
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.running)
	c.running = nil
	if err == nil {
		c.known = known
	} else {
		c.failedAt = m.now()
	}
	warn := func(reason string) {
		m.log.Warn().Str("version", m.runnerVersion).Str("reason", reason).
			Msg("The checksum of the Actions runner is not known, so a download of it is not checked")
	}
	switch {
	case ctx.Err() != nil: // arvm stops
	case err != nil:
		if !c.warned {
			warn(shorten(cleanOutput(err.Error())))
		}
		c.warned = true
	case slices.Contains(slices.Collect(maps.Values(known)), ""):
		warn("GitHub does not say it")
	case c.warned:
		m.log.Info().Str("version", m.runnerVersion).
			Msg("The checksum of the Actions runner is known now, so a download of it is checked")
	}
}
