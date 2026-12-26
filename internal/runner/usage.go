package runner

import (
	"context"
	"database/sql"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/jobusage"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// readDiskUse asks a backend how much disk an instance uses. It returns false if the
// backend cannot tell, and only logs errors.
func (m *Manager) readDiskUse(ctx context.Context, b types.Backend, runnerID, instanceID string) (int64, bool) {
	meter, ok := b.(types.DiskMeter)
	if !ok || !meter.MeasuresDisk() {
		return 0, false
	}
	size, err := bounded(ctx, m.logTimeout, func(ctx context.Context) (int64, error) { return meter.DiskUse(ctx, instanceID) })
	if err != nil {
		m.log.Warn().Err(err).Str("runner", runnerID).Msg("Failed to read how much disk a runner uses")
		return 0, false
	}
	return size, true
}

// saveDiskStart saves how much disk an instance uses before it gets a job. It does so in
// the background, so that the runner does not start later. The caller is tracked by the
// wait group.
func (m *Manager) saveDiskStart(ctx context.Context, b types.Backend, runnerID, instanceID string) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		size, ok := m.readDiskUse(ctx, b, runnerID, instanceID)
		if !ok {
			return
		}
		if err := m.store.SetRunnerDiskStart(runnerID, size); err != nil {
			m.log.Error().Err(err).Str("runner", runnerID).Msg("Failed to save how much disk a runner uses")
		}
	}()
}

// jobUsage returns what the job of a runner used, given what its instance says. The
// instance has answered, so the backend is asked for the rest.
func (m *Manager) jobUsage(ctx context.Context, b types.Backend, r *store.Runner, n jobusage.Numbers) store.JobUsage {
	u := store.JobUsage{
		CPUSeconds:      sql.NullFloat64{Float64: (time.Duration(n.CPU.Int64) * time.Microsecond).Seconds(), Valid: n.CPU.Valid},
		MemoryPeakBytes: n.Memory,
		DiskUsedBytes:   n.Disk,
	}
	if r.DiskStartBytes.Valid {
		if size, ok := m.readDiskUse(ctx, b, r.ID, r.InstanceID.String); ok {
			u.DiskEndBytes = sql.NullInt64{Int64: max(size-r.DiskStartBytes.Int64, 0), Valid: true}
		}
	}
	return u
}
