package runner

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// checksumRetry is the shortest time between two attempts to look up checksums. GitHub
// allows 60 requests per hour and address without a login.
const checksumRetry = 5 * time.Minute

// checksums knows the checksums of the Actions runner, for the version that is installed.
type checksums struct {
	mu       sync.Mutex
	known    map[string]string // By architecture, or nil
	running  chan struct{}     // Closed at the end of a lookup, or nil
	failedAt time.Time
	warned   bool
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
	known, err := m.lookUpChecksums(ctx, m.runnerVersion)

	c := &m.checksums
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.running)
	c.running = nil
	reason := "GitHub does not say it"
	if err != nil {
		c.failedAt = m.now()
		reason = shorten(cleanOutput(err.Error()))
	} else {
		c.known = known
	}
	if ctx.Err() != nil || c.warned || err == nil && !slices.Contains(slices.Collect(maps.Values(known)), "") {
		return
	}
	c.warned = true
	m.log.Warn().Str("version", m.runnerVersion).Str("reason", reason).
		Msg("The checksum of the Actions runner is not known, so its download is not checked")
}
