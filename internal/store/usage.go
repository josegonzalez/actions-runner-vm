package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// settingJobHistorySince is the key of the time since when the database has all jobs that
// ended, as in RFC 3339.
const settingJobHistorySince = "job_history_since"

// maxJobTime is longer than any job runs. GitHub ends a job after 5 days. If a job took
// longer, its times are wrong.
const maxJobTime = 100 * 24 * time.Hour

// JobHistorySince returns the time since when the database has all jobs that ended. Older
// ones were deleted, or arvm did not run yet.
func (s *Store) JobHistorySince() (time.Time, error) {
	now := time.Now()
	since, found, err := s.savedJobHistory()
	// A saved time in the future says that the clock is wrong, or was. It stays, since it is
	// right again once a clock that is behind is corrected
	if err != nil || found && !since.After(now) {
		return since, err
	}
	since, found, err = s.firstJobEnd()
	if err != nil || found && !since.After(now) {
		return since, err
	}
	return now, nil
}

func (s *Store) savedJobHistory() (since time.Time, found bool, err error) {
	value, found, err := s.GetSetting(settingJobHistorySince)
	if err == nil && found {
		since, err = time.Parse(time.RFC3339Nano, value)
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("failed to load the start of the job history: %w", err)
	}
	return since, found, nil
}

func (s *Store) firstJobEnd() (end time.Time, found bool, err error) {
	var first sql.NullString
	if err := s.db.QueryRow(`SELECT strftime('%Y-%m-%dT%H:%M:%fZ', MIN(julianday(completed_at))) FROM jobs`).Scan(&first); err != nil {
		return time.Time{}, false, fmt.Errorf("failed to find the first job: %w", err)
	}
	end, err = time.Parse(time.RFC3339Nano, first.String)
	return end, err == nil, nil
}

// startJobHistory saves since when the database has all jobs, if it is not saved yet.
func (s *Store) startJobHistory() error {
	_, found, err := s.GetSetting(settingJobHistorySince)
	if err != nil {
		return fmt.Errorf("failed to load the start of the job history: %w", err)
	}
	if found {
		return nil
	}
	// Older versions did not save it. Nothing says how long they kept jobs, so only the
	// time since the first one is sure, also if the clock is behind now
	since, found, err := s.firstJobEnd()
	if err != nil {
		return err
	}
	if !found {
		since = time.Now()
	}
	return s.saveJobHistory(since)
}

// shortenJobHistory saves that jobs from before the cutoff are deleted. It never makes the
// saved time earlier, whatever the clock says.
func (s *Store) shortenJobHistory(cutoff time.Time) error {
	// If the saved time cannot be read, the cutoff replaces it
	since, found, err := s.savedJobHistory()
	if err == nil && !found {
		since, err = s.JobHistorySince()
	}
	if err == nil && !since.Before(cutoff) {
		return nil
	}
	return s.saveJobHistory(cutoff)
}

func (s *Store) saveJobHistory(since time.Time) error {
	if err := s.SetSetting(settingJobHistorySince, since.UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("failed to save the start of the job history: %w", err)
	}
	return nil
}

// JobTime is how long a job ran.
type JobTime struct {
	Repository string // Empty if it is not known
	PoolID     string
	Duration   time.Duration // Exact to the millisecond
	Known      bool          // Whether arvm knows the duration. It does not if the times are impossible
}

// EachJobTime calls each for the jobs that ended since a time, in no order. Those of which
// arvm does not know the end count from their start. An empty poolID stands for all pools.
func (s *Store) EachJobTime(ctx context.Context, since time.Time, poolID string, each func(JobTime)) error {
	// The end of a job without a result is only when arvm noticed that it is over
	query := `SELECT COALESCE(repository, ''), pool_id, CASE WHEN status = 'completed' AND result IS NOT NULL
			THEN CAST(ROUND((julianday(completed_at) - julianday(started_at)) * 86400000) AS INTEGER) END
		FROM jobs WHERE julianday(CASE status WHEN 'completed' THEN completed_at WHEN ? THEN started_at END) >= julianday(?)`
	args := []any{JobUnknown, since}
	if poolID != "" {
		query += " AND pool_id = ?"
		args = append(args, poolID)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var job JobTime
		var ms sql.NullInt64
		if err := rows.Scan(&job.Repository, &job.PoolID, &ms); err != nil {
			return err
		}
		if ms.Valid && ms.Int64 >= 0 && ms.Int64 <= maxJobTime.Milliseconds() {
			job.Duration, job.Known = time.Duration(ms.Int64)*time.Millisecond, true
		}
		each(job)
	}
	return rows.Err()
}
