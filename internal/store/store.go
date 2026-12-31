// Package store provides SQLite persistence.
package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	_ "modernc.org/sqlite"
)

// Store is the SQLite storage layer.
//
// Times are stored as text, in the time zone of the value or, for
// CURRENT_TIMESTAMP, in UTC without an offset. Queries must therefore compare
// and sort them with julianday(), which is accurate to the millisecond.
type Store struct {
	db   *sql.DB
	lock *FileLock // nil unless NewLocked opened the store
}

// dsnOptions configure each connection. julianday() cannot read the driver's
// default time format, so _time_format is needed for queries to work.
const dsnOptions = "?_journal_mode=WAL&_busy_timeout=5000&_synchronous=NORMAL&_time_format=sqlite"

// New creates a new Store and runs migrations. It does not change the mode of the files,
// unlike NewLocked and NewUnlocked.
func New(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+dsnOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Test connection
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to run migrations: %w", err)
	}

	return s, nil
}

// markJobsWithoutRunner updates the jobs of runners that older versions deleted without
// changing their jobs.
func (s *Store) markJobsWithoutRunner() error {
	if _, err := s.db.Exec(`
		UPDATE jobs SET status = ? WHERE status = 'in_progress' AND completed_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM runners WHERE runners.id = jobs.runner_id)
	`, JobUnknown); err != nil {
		return fmt.Errorf("failed to update jobs without a runner: %w", err)
	}
	return nil
}

// Close closes the database connection, and then releases the lock.
func (s *Store) Close() error {
	return errors.Join(s.db.Close(), s.lock.Release())
}

// DB returns the underlying database connection.
func (s *Store) DB() *sql.DB {
	return s.db
}

func (s *Store) migrate() error {
	migrations := []string{
		`CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS runners (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			pool_id TEXT NOT NULL,
			backend_type TEXT NOT NULL,
			provider TEXT NOT NULL DEFAULT 'github',
			instance_id TEXT,
			github_runner_id INTEGER,
			jit_config TEXT,
			state TEXT NOT NULL DEFAULT 'pending',
			current_job_id INTEGER,
			error_message TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			started_at DATETIME,
			registered_at DATETIME,
			busy_at DATETIME,
			completed_at DATETIME,
			disabled INTEGER NOT NULL DEFAULT 0,
			job_stopped_at DATETIME,
			job_stop_limit TEXT,
			job_ended_at DATETIME,
			output_final INTEGER NOT NULL DEFAULT 0,
			disk_start_bytes INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_runners_pool ON runners(pool_id)`,
		`CREATE INDEX IF NOT EXISTS idx_runners_state ON runners(state)`,
		`CREATE TABLE IF NOT EXISTS jobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			provider TEXT NOT NULL DEFAULT 'github',
			github_job_id INTEGER NOT NULL,
			github_run_id INTEGER,
			runner_id TEXT,
			pool_id TEXT NOT NULL,
			repository TEXT,
			workflow_name TEXT,
			job_name TEXT,
			labels TEXT,
			status TEXT NOT NULL DEFAULT 'queued',
			queued_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			assigned_at DATETIME,
			started_at DATETIME,
			completed_at DATETIME,
			result TEXT,
			cpu_seconds REAL,
			memory_peak_bytes INTEGER,
			disk_used_bytes INTEGER,
			disk_end_bytes INTEGER,
			FOREIGN KEY (runner_id) REFERENCES runners(id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_github_job ON jobs(github_job_id)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_runner ON jobs(runner_id)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_status ON jobs(status)`,
		`CREATE TABLE IF NOT EXISTS pools (
			name TEXT PRIMARY KEY,
			enabled INTEGER DEFAULT 1,
			current_runners INTEGER DEFAULT 0,
			updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS runner_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			runner_id TEXT NOT NULL,
			timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
			level TEXT,
			message TEXT,
			skipped INTEGER NOT NULL DEFAULT 0,
			FOREIGN KEY (runner_id) REFERENCES runners(id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_runner_logs_runner ON runner_logs(runner_id)`,
		`CREATE TABLE IF NOT EXISTS events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
			event_type TEXT NOT NULL,
			entity_type TEXT,
			entity_id TEXT,
			data TEXT,
			actor TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_events_type ON events(event_type)`,
		`CREATE INDEX IF NOT EXISTS idx_events_entity ON events(entity_type, entity_id)`,
		`CREATE TABLE IF NOT EXISTS api_tokens (
			id TEXT PRIMARY KEY,
			name TEXT,
			token_hash TEXT NOT NULL UNIQUE,
			scopes TEXT,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			last_used_at DATETIME,
			expires_at DATETIME,
			revoked INTEGER DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at DATETIME NOT NULL
		)`,
	}

	for i, migration := range migrations {
		if _, err := s.db.Exec(migration); err != nil {
			return fmt.Errorf("migration %d failed: %w", i, err)
		}
	}

	// Databases created by older versions lack these columns
	for _, c := range []struct{ table, name, definition string }{
		{"runner_logs", "skipped", "INTEGER NOT NULL DEFAULT 0"},
		{"runners", "provider", "TEXT NOT NULL DEFAULT 'github'"},
		{"jobs", "provider", "TEXT NOT NULL DEFAULT 'github'"},
		{"runners", "disabled", "INTEGER NOT NULL DEFAULT 0"},
		{"runners", "job_stopped_at", "DATETIME"},
		{"runners", "job_stop_limit", "TEXT"},
		{"runners", "job_ended_at", "DATETIME"},
		{"runners", "output_final", "INTEGER NOT NULL DEFAULT 0"},
		{"runners", "disk_start_bytes", "INTEGER"},
		{"jobs", "cpu_seconds", "REAL"},
		{"jobs", "memory_peak_bytes", "INTEGER"},
		{"jobs", "disk_used_bytes", "INTEGER"},
		{"jobs", "disk_end_bytes", "INTEGER"},
	} {
		if err := s.addColumn(c.table, c.name, c.definition); err != nil {
			return err
		}
	}

	return nil
}

// addColumn adds a column to a table that does not have it yet.
func (s *Store) addColumn(table, name, definition string) error {
	found, err := s.hasColumn(table, name)
	if err != nil || found {
		return err
	}
	if _, err := s.db.Exec("ALTER TABLE " + table + " ADD COLUMN " + name + " " + definition); err != nil {
		// Another process that opened the database may have just added it
		if found, checkErr := s.hasColumn(table, name); checkErr == nil && found {
			return nil
		}
		return fmt.Errorf("failed to extend %s: %w", table, err)
	}
	return nil
}

func (s *Store) hasColumn(table, name string) (bool, error) {
	var found bool
	if err := s.db.QueryRow(`SELECT COUNT(*) > 0 FROM pragma_table_info(?) WHERE name = ?`, table, name).Scan(&found); err != nil {
		return false, fmt.Errorf("failed to inspect %s: %w", table, err)
	}
	return found, nil
}

// Runner represents a runner in the database.
type Runner struct {
	ID             string
	Name           string
	PoolID         string
	BackendType    string
	Provider       string // Never changes. Empty means GitHub when creating a runner
	InstanceID     sql.NullString
	GitHubRunnerID sql.NullInt64 // ID that the provider gave the runner
	JITConfig      sql.NullString
	State          string
	CurrentJobID   sql.NullInt64
	ErrorMessage   sql.NullString
	CreatedAt      time.Time
	UpdatedAt      time.Time
	StartedAt      sql.NullTime
	RegisteredAt   sql.NullTime
	BusyAt         sql.NullTime
	CompletedAt    sql.NullTime // When the instance of a terminating runner was gone
	// Disabled means that the provider was asked to give the runner no more jobs.
	// Only SetRunnerDisabled changes it.
	Disabled bool
	// JobStoppedAt is when arvm began to stop the job since it ran longer than
	// JobStopLimit. Only SetJobStopped changes them.
	JobStoppedAt sql.NullTime
	JobStopLimit sql.NullString
	// JobEndedAt is when the runner's job ended. It is not set for a job that ended with
	// an older version of arvm.
	JobEndedAt sql.NullTime
	// OutputFinal means that arvm has read the output of a kept runner, or tried to, and
	// does not read it again. Only SetOutputFinal changes it.
	OutputFinal bool
	// DiskStartBytes is how much disk the instance used before the runner started. It is
	// not set if the backend cannot tell. Only SetRunnerDiskStart changes it.
	DiskStartBytes sql.NullInt64
}

// runnerColumns are the columns that scanRunner reads.
const runnerColumns = `id, name, pool_id, backend_type, provider, instance_id, github_runner_id, jit_config,
	state, current_job_id, error_message, created_at, updated_at,
	started_at, registered_at, busy_at, completed_at, disabled, job_stopped_at, job_stop_limit, job_ended_at,
	output_final, disk_start_bytes`

// scanRunner reads a runner from a row of runnerColumns.
func scanRunner(row interface{ Scan(dest ...any) error }) (*Runner, error) {
	r := &Runner{}
	err := row.Scan(
		&r.ID, &r.Name, &r.PoolID, &r.BackendType, &r.Provider, &r.InstanceID, &r.GitHubRunnerID,
		&r.JITConfig, &r.State, &r.CurrentJobID, &r.ErrorMessage, &r.CreatedAt,
		&r.UpdatedAt, &r.StartedAt, &r.RegisteredAt, &r.BusyAt, &r.CompletedAt,
		&r.Disabled, &r.JobStoppedAt, &r.JobStopLimit, &r.JobEndedAt,
		&r.OutputFinal, &r.DiskStartBytes,
	)
	return r, err
}

// CreateRunner creates a new runner record.
func (s *Store) CreateRunner(r *Runner) error {
	r.Provider = cmp.Or(r.Provider, config.ProviderGitHub)
	_, err := s.db.Exec(`
		INSERT INTO runners (id, name, pool_id, backend_type, provider, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, r.ID, r.Name, r.PoolID, r.BackendType, r.Provider, r.State, r.CreatedAt, r.UpdatedAt)
	return err
}

// GetRunner retrieves a runner by ID.
func (s *Store) GetRunner(id string) (*Runner, error) {
	return s.getRunner("id = ?", id)
}

// GetRunnerByName retrieves a runner by name.
func (s *Store) GetRunnerByName(name string) (*Runner, error) {
	return s.getRunner("name = ?", name)
}

// GetRunnerByProviderID retrieves the latest runner with the given ID at its
// provider. IDs can repeat, for example after the provider was reinstalled.
func (s *Store) GetRunnerByProviderID(provider string, id int64) (*Runner, error) {
	if id == 0 {
		return nil, nil // Several runners without a registration can have it
	}
	return s.getRunner("provider = ? AND github_runner_id = ? ORDER BY julianday(created_at) DESC, rowid DESC LIMIT 1",
		cmp.Or(provider, config.ProviderGitHub), id)
}

func (s *Store) getRunner(condition string, args ...any) (*Runner, error) {
	r, err := scanRunner(s.db.QueryRow("SELECT "+runnerColumns+" FROM runners WHERE "+condition, args...))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return r, err
}

// UpdateRunner updates a runner record.
func (s *Store) UpdateRunner(r *Runner) error {
	r.UpdatedAt = time.Now()
	_, err := s.db.Exec(`
		UPDATE runners SET
			instance_id = ?, github_runner_id = ?, jit_config = ?, state = ?,
			current_job_id = ?, error_message = ?, updated_at = ?,
			started_at = ?, registered_at = ?, busy_at = ?, completed_at = ?,
			job_ended_at = ?
		WHERE id = ?
	`, r.InstanceID, r.GitHubRunnerID, r.JITConfig, r.State, r.CurrentJobID,
		r.ErrorMessage, r.UpdatedAt, r.StartedAt, r.RegisteredAt, r.BusyAt,
		r.CompletedAt, r.JobEndedAt, r.ID)
	return err
}

// SetRunnerDisabled saves whether a runner is disabled at its provider. It does
// not count as an update of the runner.
func (s *Store) SetRunnerDisabled(id string, disabled bool) error {
	_, err := s.db.Exec("UPDATE runners SET disabled = ? WHERE id = ?", disabled, id)
	return err
}

// SetJobStopped saves when arvm began to stop the job of a runner, and the limit that the
// job was over. An empty limit means that the job may go on. It does not count as an
// update of the runner.
func (s *Store) SetJobStopped(id, limit string, at time.Time) error {
	_, err := s.db.Exec("UPDATE runners SET job_stopped_at = ?, job_stop_limit = ? WHERE id = ?",
		sql.NullTime{Time: at, Valid: limit != ""}, sql.NullString{String: limit, Valid: limit != ""}, id)
	return err
}

// SetOutputFinal saves that the output of a runner is not read any more. It does not count
// as an update of the runner.
func (s *Store) SetOutputFinal(id string) error {
	_, err := s.db.Exec("UPDATE runners SET output_final = 1 WHERE id = ?", id)
	return err
}

// SetRunnerDiskStart saves how much disk the instance of a runner used before the runner
// started. It does not count as an update of the runner.
func (s *Store) SetRunnerDiskStart(id string, size int64) error {
	_, err := s.db.Exec("UPDATE runners SET disk_start_bytes = ? WHERE id = ?", size, id)
	return err
}

// ListRunners returns runners matching the given criteria.
func (s *Store) ListRunners(poolID, state string) ([]*Runner, error) {
	query := "SELECT " + runnerColumns + " FROM runners WHERE 1=1"
	args := []interface{}{}

	if poolID != "" {
		query += " AND pool_id = ?"
		args = append(args, poolID)
	}
	if state != "" {
		query += " AND state = ?"
		args = append(args, state)
	}
	query += " ORDER BY julianday(created_at) DESC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runners []*Runner
	for rows.Next() {
		r, err := scanRunner(rows)
		if err != nil {
			return nil, err
		}
		runners = append(runners, r)
	}
	return runners, rows.Err()
}

// DeleteRunner removes a runner record. If its job has not completed, the job
// becomes JobUnknown.
func (s *Store) DeleteRunner(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec("UPDATE jobs SET status = ? WHERE runner_id = ? AND completed_at IS NULL", JobUnknown, id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM runners WHERE id = ?", id); err != nil {
		return err
	}
	return tx.Commit()
}

// JobUnknown is the status of a job whose runner is gone, but that no message said
// was over. It has no result and no end, unless a late message still says so, or it
// starts on another runner.
const JobUnknown = "unknown"

// Job represents a job in the database.
type Job struct {
	ID           int64
	Provider     string        // Never changes. Empty means GitHub when creating a job
	GitHubJobID  int64         // ID that the provider gave the job
	GitHubRunID  sql.NullInt64 // ID that the provider gave the workflow run
	RunnerID     sql.NullString
	PoolID       string
	Repository   sql.NullString
	WorkflowName sql.NullString
	JobName      sql.NullString
	Labels       sql.NullString
	Status       string
	QueuedAt     time.Time
	AssignedAt   sql.NullTime
	StartedAt    sql.NullTime
	CompletedAt  sql.NullTime
	Result       sql.NullString
	Usage        JobUsage // Only SetJobUsage changes it
}

// JobUsage is what a job used, as far as it is known.
type JobUsage struct {
	CPUSeconds      sql.NullFloat64
	MemoryPeakBytes sql.NullInt64
	DiskUsedBytes   sql.NullInt64 // The most at any time, beyond what was used at the start
	DiskEndBytes    sql.NullInt64 // The same at the end of the job, if the most is not known
}

// WholeMB returns bytes as MB of 1024 KB, rounded up, or nil if there is no value.
func WholeMB(bytes sql.NullInt64) *int64 {
	if !bytes.Valid {
		return nil
	}
	mb := (bytes.Int64 + 1<<20 - 1) >> 20
	return &mb
}

// jobColumns are the columns that scanJob reads.
const jobColumns = `id, provider, github_job_id, github_run_id, runner_id, pool_id, repository, workflow_name,
	job_name, labels, status, queued_at, assigned_at, started_at, completed_at, result,
	cpu_seconds, memory_peak_bytes, disk_used_bytes, disk_end_bytes`

// scanJob reads a job from a row of jobColumns.
func scanJob(row interface{ Scan(dest ...any) error }) (*Job, error) {
	j := &Job{}
	err := row.Scan(
		&j.ID, &j.Provider, &j.GitHubJobID, &j.GitHubRunID, &j.RunnerID, &j.PoolID,
		&j.Repository, &j.WorkflowName, &j.JobName, &j.Labels, &j.Status,
		&j.QueuedAt, &j.AssignedAt, &j.StartedAt, &j.CompletedAt, &j.Result,
		&j.Usage.CPUSeconds, &j.Usage.MemoryPeakBytes, &j.Usage.DiskUsedBytes, &j.Usage.DiskEndBytes,
	)
	return j, err
}

// CreateJob creates a new job record.
func (s *Store) CreateJob(j *Job) error {
	j.Provider = cmp.Or(j.Provider, config.ProviderGitHub)
	result, err := s.db.Exec(`
		INSERT INTO jobs (provider, github_job_id, github_run_id, pool_id, repository, workflow_name, job_name, labels, status, queued_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, j.Provider, j.GitHubJobID, j.GitHubRunID, j.PoolID, j.Repository, j.WorkflowName, j.JobName, j.Labels, j.Status, j.QueuedAt)
	if err != nil {
		return err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	j.ID = id
	return nil
}

// JobMatch says which of several jobs with the same ID is meant. IDs can repeat, for
// example after the provider was reinstalled.
type JobMatch struct {
	LastOld    int64  // Only jobs after the one with this ID in the database count
	Repository string // Empty if it is not known
	RunID      int64  // 0 if it is not known
}

// GetJobByProviderID retrieves the latest job with the given ID at its provider that
// matches. A job whose repository or run is not known matches any.
func (s *Store) GetJobByProviderID(provider string, id int64, match JobMatch) (*Job, error) {
	return s.getJob(`provider = ? AND github_job_id = ? AND id > ?
		AND (? = '' OR COALESCE(repository, '') IN ('', ?))
		AND (? = 0 OR COALESCE(github_run_id, 0) IN (0, ?))`,
		cmp.Or(provider, config.ProviderGitHub), id, match.LastOld,
		match.Repository, match.Repository, match.RunID, match.RunID)
}

// GetJobOfRunner retrieves the job that has the given ID at its provider and ran
// on a runner.
func (s *Store) GetJobOfRunner(provider string, id int64, runnerID string) (*Job, error) {
	return s.getJob("provider = ? AND github_job_id = ? AND runner_id = ?",
		cmp.Or(provider, config.ProviderGitHub), id, runnerID)
}

// DeleteJob removes a job record.
func (s *Store) DeleteJob(id int64) error {
	_, err := s.db.Exec("DELETE FROM jobs WHERE id = ?", id)
	return err
}

// GetUnfinishedJob retrieves the latest job with the given ID at its provider that
// has not completed.
func (s *Store) GetUnfinishedJob(provider string, id int64) (*Job, error) {
	return s.getJob("provider = ? AND github_job_id = ? AND completed_at IS NULL",
		cmp.Or(provider, config.ProviderGitHub), id)
}

// getJob returns the latest job that matches a condition.
func (s *Store) getJob(condition string, args ...any) (*Job, error) {
	j, err := scanJob(s.db.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE "+condition+" ORDER BY id DESC LIMIT 1", args...))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return j, err
}

// UpdateJob updates a job record.
func (s *Store) UpdateJob(j *Job) error {
	_, err := s.db.Exec(`
		UPDATE jobs SET
			runner_id = ?, status = ?, assigned_at = ?, started_at = ?, completed_at = ?, result = ?
		WHERE id = ?
	`, j.RunnerID, j.Status, j.AssignedAt, j.StartedAt, j.CompletedAt, j.Result, j.ID)
	return err
}

// SetJobUsage saves what the newest job of a runner used, unless that is already known. It
// does nothing if the runner had no job.
func (s *Store) SetJobUsage(runnerID string, u JobUsage) error {
	_, err := s.db.Exec(`
		UPDATE jobs SET cpu_seconds = ?, memory_peak_bytes = ?, disk_used_bytes = ?, disk_end_bytes = ?
		WHERE id = (SELECT MAX(id) FROM jobs WHERE runner_id = ?)
			AND cpu_seconds IS NULL AND memory_peak_bytes IS NULL AND disk_used_bytes IS NULL AND disk_end_bytes IS NULL
	`, u.CPUSeconds, u.MemoryPeakBytes, u.DiskUsedBytes, u.DiskEndBytes, runnerID)
	return err
}

// ListJobs returns jobs within the given time range.
func (s *Store) ListJobs(since time.Time, poolID string) ([]*Job, error) {
	query := "SELECT " + jobColumns + " FROM jobs WHERE julianday(queued_at) >= julianday(?)"
	args := []interface{}{since}

	if poolID != "" {
		query += " AND pool_id = ?"
		args = append(args, poolID)
	}
	query += " ORDER BY julianday(queued_at) DESC, id DESC"
	return s.listJobs(query, args...)
}

// ListUnfinishedJobs returns the jobs of a provider that have not completed,
// newest first.
func (s *Store) ListUnfinishedJobs(provider string) ([]*Job, error) {
	return s.listJobs("SELECT "+jobColumns+" FROM jobs WHERE provider = ? AND completed_at IS NULL ORDER BY id DESC",
		cmp.Or(provider, config.ProviderGitHub))
}

func (s *Store) listJobs(query string, args ...any) ([]*Job, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

// PoolState represents pool state in the database.
type PoolState struct {
	Name           string
	Enabled        bool
	CurrentRunners int
	UpdatedAt      time.Time
}

// UpsertPoolState updates or inserts pool state.
func (s *Store) UpsertPoolState(p *PoolState) error {
	p.UpdatedAt = time.Now()
	_, err := s.db.Exec(`
		INSERT INTO pools (name, enabled, current_runners, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			enabled = excluded.enabled,
			current_runners = excluded.current_runners,
			updated_at = excluded.updated_at
	`, p.Name, p.Enabled, p.CurrentRunners, p.UpdatedAt)
	return err
}

// GetPoolState retrieves pool state.
func (s *Store) GetPoolState(name string) (*PoolState, error) {
	p := &PoolState{}
	err := s.db.QueryRow(`
		SELECT name, enabled, current_runners, updated_at FROM pools WHERE name = ?
	`, name).Scan(&p.Name, &p.Enabled, &p.CurrentRunners, &p.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

// DeletePoolState deletes the state of a pool, if there is one.
func (s *Store) DeletePoolState(name string) error {
	_, err := s.db.Exec(`DELETE FROM pools WHERE name = ?`, name)
	return err
}

// StateCount counts the runners of a pool that have the same state.
type StateCount struct {
	Total         int
	WithInstances int // Those that arvm has created an instance for, or started to
	// ForJobs counts those that can get jobs of the pool. That needs its provider,
	// and a runner that is disabled there only finishes the job that it has.
	ForJobs int
}

// CountRunnersByState counts the runners of a pool by state. provider is that of
// the pool.
func (s *Store) CountRunnersByState(poolID, provider string) (map[string]StateCount, error) {
	rows, err := s.db.Query(`
		SELECT state, COUNT(*), COUNT(NULLIF(instance_id, '')),
			SUM(provider = ? AND (disabled = 0 OR state = 'busy'))
		FROM runners WHERE pool_id = ? GROUP BY state
	`, cmp.Or(provider, config.ProviderGitHub), poolID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := make(map[string]StateCount)
	for rows.Next() {
		var state string
		var count StateCount
		if err := rows.Scan(&state, &count.Total, &count.WithInstances, &count.ForJobs); err != nil {
			return nil, err
		}
		counts[state] = count
	}
	return counts, rows.Err()
}

// RunnerGroup identifies the runners of a pool that have the same state.
type RunnerGroup struct {
	PoolID string
	State  string
}

// CountRunners counts the runners of all pools by state. Groups without runners
// are left out.
func (s *Store) CountRunners() (map[RunnerGroup]int, error) {
	rows, err := s.db.Query(`SELECT pool_id, state, COUNT(*) FROM runners GROUP BY pool_id, state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := make(map[RunnerGroup]int)
	for rows.Next() {
		var group RunnerGroup
		var count int
		if err := rows.Scan(&group.PoolID, &group.State, &count); err != nil {
			return nil, err
		}
		counts[group] = count
	}
	return counts, rows.Err()
}

// CountActiveRunners counts runners that are not completed. Failed and terminating
// ones only count while they have an instance. An empty poolID counts runners across
// all pools.
func (s *Store) CountActiveRunners(poolID string) (int, error) {
	query := `SELECT COUNT(*) FROM runners WHERE state != 'completed'
		AND (state NOT IN ('failed', 'terminating') OR COALESCE(instance_id, '') != '')`
	args := []interface{}{}
	if poolID != "" {
		query += ` AND pool_id = ?`
		args = append(args, poolID)
	}

	var count int
	if err := s.db.QueryRow(query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// CountRunnersOf counts the runners of a provider that may have a job. Those whose job is
// over do not count, nor do failed and terminating ones whose instance is gone.
func (s *Store) CountRunnersOf(provider string) (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM runners WHERE provider = ? AND job_ended_at IS NULL
		AND (state NOT IN ('failed', 'terminating') OR COALESCE(instance_id, '') != '')`,
		cmp.Or(provider, config.ProviderGitHub)).Scan(&count)
	return count, err
}

// SettingGitHubServer is the key of the GitHub server that the runners in the
// database are registered with, as config.GitHubConfig.Server returns it.
const SettingGitHubServer = "github_server"

// EndOldJobs gives the jobs of a provider that have not completed the status
// JobUnknown, since it is another server now and sends no messages about them.
func (s *Store) EndOldJobs(provider string) error {
	_, err := s.db.Exec("UPDATE jobs SET status = ? WHERE provider = ? AND completed_at IS NULL", JobUnknown, provider)
	return err
}

// SettingPausedSince is the key of the time since when arvm is paused, as in RFC
// 3339. There is no such setting while it is not paused.
const SettingPausedSince = "paused_since"

// SettingReportedProblems is the key of the problems that notify has reported.
const SettingReportedProblems = "reported_problems"

// GetSetting returns a value that arvm remembers across restarts, and whether
// there is one.
func (s *Store) GetSetting(key string) (value string, found bool, err error) {
	err = s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return value, err == nil, err
}

// SetSetting adds or replaces a value that arvm remembers across restarts.
func (s *Store) SetSetting(key, value string) error {
	return s.SetSettings(map[string]string{key: value})
}

// SetSettings is SetSetting for several values. After an error, none of them has
// changed.
func (s *Store) SetSettings(settings map[string]string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now()
	for _, key := range slices.Sorted(maps.Keys(settings)) {
		if _, err := tx.Exec(`
			INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
		`, key, settings[key], now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteSetting deletes a value, if there is one.
func (s *Store) DeleteSetting(key string) error {
	_, err := s.db.Exec(`DELETE FROM settings WHERE key = ?`, key)
	return err
}

// LogLevelRunner marks the output of the Actions runner. A runner has at most
// one such entry, see SaveRunnerOutput.
const LogLevelRunner = "runner"

// LogLevelShell marks that someone started a shell or a command in the instance.
const LogLevelShell = "shell"

// RunnerLog is a log entry of a runner. Its message can have many lines.
type RunnerLog struct {
	ID        int64
	Timestamp time.Time
	Level     string
	Message   string
	// Skipped is the number of bytes left out before the message.
	Skipped int64
}

// AddRunnerLog adds a log entry for a runner. skipped is the number of bytes
// that were left out before the message.
func (s *Store) AddRunnerLog(runnerID, level, message string, skipped int64) error {
	_, err := s.db.Exec(`
		INSERT INTO runner_logs (runner_id, level, message, skipped) VALUES (?, ?, ?, ?)
	`, runnerID, level, message, skipped)
	return err
}

// AddRunnerLogOnce adds a log entry for a runner, unless it has one of that level.
func (s *Store) AddRunnerLogOnce(runnerID, level, message string) error {
	_, err := s.db.Exec(`
		INSERT INTO runner_logs (runner_id, level, message)
		SELECT ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM runner_logs WHERE runner_id = ? AND level = ?)
	`, runnerID, level, message, runnerID, level)
	return err
}

// DeleteRunnerLogs deletes the log entries of a level of the runners whose ID starts
// with a text. That can be a whole ID.
func (s *Store) DeleteRunnerLogs(idPrefix, level string) error {
	if idPrefix == "" {
		return errors.New("no runner")
	}
	// Unlike LIKE, a range uses the index
	_, err := s.db.Exec("DELETE FROM runner_logs WHERE runner_id >= ? AND runner_id < ? AND level = ?",
		idPrefix, idPrefix+"\U0010FFFF", level)
	return err
}

// SaveRunnerOutput stores the output of the Actions runner. It replaces what
// was saved before, unless that reaches further, so that saving it more than
// once does not repeat it. skipped is the number of bytes left out before it.
func (s *Store) SaveRunnerOutput(runnerID, output string, skipped int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		DELETE FROM runner_logs
		WHERE runner_id = ? AND level = ? AND skipped + length(CAST(message AS BLOB)) <= ?
	`, runnerID, LogLevelRunner, skipped+int64(len(output))); err != nil {
		return err
	}
	if _, err := tx.Exec(`
		INSERT INTO runner_logs (runner_id, level, message, skipped)
		SELECT ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM runner_logs WHERE runner_id = ? AND level = ?)
	`, runnerID, LogLevelRunner, output, skipped, runnerID, LogLevelRunner); err != nil {
		return err
	}
	return tx.Commit()
}

// ListRunnerLogs returns the log entries of a runner that were added after the
// entry with the given ID, oldest first. Use 0 to get all of them.
func (s *Store) ListRunnerLogs(runnerID string, afterID int64) ([]RunnerLog, error) {
	rows, err := s.db.Query(`
		SELECT id, timestamp, COALESCE(level, ''), COALESCE(message, ''), skipped FROM runner_logs
		WHERE runner_id = ? AND id > ?
		ORDER BY id
	`, runnerID, afterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var logs []RunnerLog
	for rows.Next() {
		var l RunnerLog
		if err := rows.Scan(&l.ID, &l.Timestamp, &l.Level, &l.Message, &l.Skipped); err != nil {
			return nil, err
		}
		logs = append(logs, l)
	}
	return logs, rows.Err()
}

// AddEvent records an event.
func (s *Store) AddEvent(eventType, entityType, entityID, data, actor string) error {
	_, err := s.db.Exec(`
		INSERT INTO events (event_type, entity_type, entity_id, data, actor)
		VALUES (?, ?, ?, ?, ?)
	`, eventType, entityType, entityID, data, actor)
	return err
}

const (
	// cleanupBatchSize limits how many rows are deleted at once, since nothing
	// else can write to the database during a delete.
	cleanupBatchSize = 500
	// cleanupPause gives waiting writers a turn between two batches.
	cleanupPause = 10 * time.Millisecond
	// maxJobDays is how long GitHub lets a job run on a self-hosted runner.
	maxJobDays = 5
)

// CleanupOldData removes data older than the retention periods. Events are kept
// as long as the job history.
func (s *Store) CleanupOldData(ctx context.Context, runnerLogDays, jobHistoryDays int) error {
	now := time.Now()
	jobCutoff := now.AddDate(0, 0, -jobHistoryDays)

	if err := s.deleteInBatches(ctx, "runner_logs", "julianday(timestamp) < julianday(?)",
		now.AddDate(0, 0, -runnerLogDays)); err != nil {
		return fmt.Errorf("failed to clean up runner logs: %w", err)
	}

	// Before the first job is deleted, so that no report counts a part of them
	if err := s.shortenJobHistory(jobCutoff); err != nil {
		return err
	}
	if err := s.deleteInBatches(ctx, "jobs", "julianday(completed_at) < julianday(?)", jobCutoff); err != nil {
		return fmt.Errorf("failed to clean up jobs: %w", err)
	}

	// A job never completes here if its completion message was missed. It is
	// over once its runner is gone. The minimum age covers runners whose backend
	// was removed from the configuration, so that their instance is left.
	if err := s.deleteInBatches(ctx, "jobs", `completed_at IS NULL
		AND julianday(started_at) < julianday(?)
		AND NOT EXISTS (SELECT 1 FROM runners WHERE runners.id = jobs.runner_id)`,
		now.AddDate(0, 0, -max(jobHistoryDays, maxJobDays))); err != nil {
		return fmt.Errorf("failed to clean up abandoned jobs: %w", err)
	}

	if err := s.deleteInBatches(ctx, "events", "julianday(timestamp) < julianday(?)", jobCutoff); err != nil {
		return fmt.Errorf("failed to clean up events: %w", err)
	}
	return nil
}

// deleteInBatches deletes the rows of a table that match a condition, which
// takes the cutoff as its only argument. Rows are looked up before each delete,
// so that the scan does not block writers.
func (s *Store) deleteInBatches(ctx context.Context, table, condition string, cutoff time.Time) error {
	lastID := int64(0)
	for {
		ids, err := s.listIDs(ctx, "SELECT id FROM "+table+" WHERE id > ? AND "+condition+" ORDER BY id LIMIT ?",
			lastID, cutoff, cleanupBatchSize)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}

		// Check the condition again, since a row may have changed in between
		query := "DELETE FROM " + table + " WHERE id IN (?" + strings.Repeat(", ?", len(ids)-1) + ") AND " + condition
		if _, err := s.db.ExecContext(ctx, query, append(ids, cutoff)...); err != nil {
			return err
		}
		if len(ids) < cleanupBatchSize {
			return nil
		}
		lastID = ids[len(ids)-1].(int64)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cleanupPause):
		}
	}
}

// listIDs returns the IDs a query selects, ready to be used as arguments.
func (s *Store) listIDs(ctx context.Context, query string, args ...interface{}) ([]interface{}, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []interface{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
