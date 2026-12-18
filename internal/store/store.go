// Package store provides SQLite persistence.
package store

import (
	"database/sql"
	"fmt"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// Store is the SQLite storage layer.
type Store struct {
	db *sql.DB
}

// New creates a new Store and runs migrations.
func New(path string) (*Store, error) {
	db, err := sql.Open("sqlite3", path+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Test connection
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("failed to run migrations: %w", err)
	}

	return s, nil
}

// Close closes the database connection.
func (s *Store) Close() error {
	return s.db.Close()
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
			completed_at DATETIME
		)`,
		`CREATE INDEX IF NOT EXISTS idx_runners_pool ON runners(pool_id)`,
		`CREATE INDEX IF NOT EXISTS idx_runners_state ON runners(state)`,
		`CREATE TABLE IF NOT EXISTS jobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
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
	}

	for i, migration := range migrations {
		if _, err := s.db.Exec(migration); err != nil {
			return fmt.Errorf("migration %d failed: %w", i, err)
		}
	}

	return nil
}

// Runner represents a runner in the database.
type Runner struct {
	ID             string
	Name           string
	PoolID         string
	BackendType    string
	InstanceID     sql.NullString
	GitHubRunnerID sql.NullInt64
	JITConfig      sql.NullString
	State          string
	CurrentJobID   sql.NullInt64
	ErrorMessage   sql.NullString
	CreatedAt      time.Time
	UpdatedAt      time.Time
	StartedAt      sql.NullTime
	RegisteredAt   sql.NullTime
	BusyAt         sql.NullTime
	CompletedAt    sql.NullTime
}

// CreateRunner creates a new runner record.
func (s *Store) CreateRunner(r *Runner) error {
	_, err := s.db.Exec(`
		INSERT INTO runners (id, name, pool_id, backend_type, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, r.ID, r.Name, r.PoolID, r.BackendType, r.State, r.CreatedAt, r.UpdatedAt)
	return err
}

// GetRunner retrieves a runner by ID.
func (s *Store) GetRunner(id string) (*Runner, error) {
	return s.getRunnerBy("id", id)
}

// GetRunnerByName retrieves a runner by name.
func (s *Store) GetRunnerByName(name string) (*Runner, error) {
	return s.getRunnerBy("name", name)
}

func (s *Store) getRunnerBy(column, value string) (*Runner, error) {
	r := &Runner{}
	err := s.db.QueryRow(`
		SELECT id, name, pool_id, backend_type, instance_id, github_runner_id, jit_config,
		       state, current_job_id, error_message, created_at, updated_at,
		       started_at, registered_at, busy_at, completed_at
		FROM runners WHERE `+column+` = ?
	`, value).Scan(
		&r.ID, &r.Name, &r.PoolID, &r.BackendType, &r.InstanceID, &r.GitHubRunnerID,
		&r.JITConfig, &r.State, &r.CurrentJobID, &r.ErrorMessage, &r.CreatedAt,
		&r.UpdatedAt, &r.StartedAt, &r.RegisteredAt, &r.BusyAt, &r.CompletedAt,
	)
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
			started_at = ?, registered_at = ?, busy_at = ?, completed_at = ?
		WHERE id = ?
	`, r.InstanceID, r.GitHubRunnerID, r.JITConfig, r.State, r.CurrentJobID,
		r.ErrorMessage, r.UpdatedAt, r.StartedAt, r.RegisteredAt, r.BusyAt,
		r.CompletedAt, r.ID)
	return err
}

// ListRunners returns runners matching the given criteria.
func (s *Store) ListRunners(poolID, state string) ([]*Runner, error) {
	query := "SELECT id, name, pool_id, backend_type, instance_id, github_runner_id, jit_config, state, current_job_id, error_message, created_at, updated_at, started_at, registered_at, busy_at, completed_at FROM runners WHERE 1=1"
	args := []interface{}{}

	if poolID != "" {
		query += " AND pool_id = ?"
		args = append(args, poolID)
	}
	if state != "" {
		query += " AND state = ?"
		args = append(args, state)
	}
	query += " ORDER BY created_at DESC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runners []*Runner
	for rows.Next() {
		r := &Runner{}
		if err := rows.Scan(
			&r.ID, &r.Name, &r.PoolID, &r.BackendType, &r.InstanceID, &r.GitHubRunnerID,
			&r.JITConfig, &r.State, &r.CurrentJobID, &r.ErrorMessage, &r.CreatedAt,
			&r.UpdatedAt, &r.StartedAt, &r.RegisteredAt, &r.BusyAt, &r.CompletedAt,
		); err != nil {
			return nil, err
		}
		runners = append(runners, r)
	}
	return runners, rows.Err()
}

// DeleteRunner removes a runner record.
func (s *Store) DeleteRunner(id string) error {
	_, err := s.db.Exec("DELETE FROM runners WHERE id = ?", id)
	return err
}

// Job represents a job in the database.
type Job struct {
	ID           int64
	GitHubJobID  int64
	GitHubRunID  sql.NullInt64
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
}

// CreateJob creates a new job record.
func (s *Store) CreateJob(j *Job) error {
	result, err := s.db.Exec(`
		INSERT INTO jobs (github_job_id, github_run_id, pool_id, repository, workflow_name, job_name, labels, status, queued_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, j.GitHubJobID, j.GitHubRunID, j.PoolID, j.Repository, j.WorkflowName, j.JobName, j.Labels, j.Status, j.QueuedAt)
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

// GetJobByGitHubID retrieves the latest job with the given GitHub ID.
func (s *Store) GetJobByGitHubID(githubJobID int64) (*Job, error) {
	j := &Job{}
	err := s.db.QueryRow(`
		SELECT id, github_job_id, github_run_id, runner_id, pool_id, repository, workflow_name,
		       job_name, labels, status, queued_at, assigned_at, started_at, completed_at, result
		FROM jobs WHERE github_job_id = ? ORDER BY id DESC LIMIT 1
	`, githubJobID).Scan(
		&j.ID, &j.GitHubJobID, &j.GitHubRunID, &j.RunnerID, &j.PoolID,
		&j.Repository, &j.WorkflowName, &j.JobName, &j.Labels, &j.Status,
		&j.QueuedAt, &j.AssignedAt, &j.StartedAt, &j.CompletedAt, &j.Result,
	)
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

// ListJobs returns jobs within the given time range.
func (s *Store) ListJobs(since time.Time, poolID string) ([]*Job, error) {
	query := "SELECT id, github_job_id, github_run_id, runner_id, pool_id, repository, workflow_name, job_name, labels, status, queued_at, assigned_at, started_at, completed_at, result FROM jobs WHERE queued_at >= ?"
	args := []interface{}{since}

	if poolID != "" {
		query += " AND pool_id = ?"
		args = append(args, poolID)
	}
	query += " ORDER BY queued_at DESC"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []*Job
	for rows.Next() {
		j := &Job{}
		if err := rows.Scan(
			&j.ID, &j.GitHubJobID, &j.GitHubRunID, &j.RunnerID, &j.PoolID,
			&j.Repository, &j.WorkflowName, &j.JobName, &j.Labels, &j.Status,
			&j.QueuedAt, &j.AssignedAt, &j.StartedAt, &j.CompletedAt, &j.Result,
		); err != nil {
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

// CountRunnersByState counts runners by state for a pool.
func (s *Store) CountRunnersByState(poolID string) (map[string]int, error) {
	rows, err := s.db.Query(`
		SELECT state, COUNT(*) FROM runners WHERE pool_id = ? GROUP BY state
	`, poolID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := make(map[string]int)
	for rows.Next() {
		var state string
		var count int
		if err := rows.Scan(&state, &count); err != nil {
			return nil, err
		}
		counts[state] = count
	}
	return counts, rows.Err()
}

// CountActiveRunners counts runners that are not completed or failed.
// An empty poolID counts runners across all pools.
func (s *Store) CountActiveRunners(poolID string) (int, error) {
	query := `SELECT COUNT(*) FROM runners WHERE state NOT IN ('completed', 'failed')`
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

// AddRunnerLog adds a log entry for a runner.
func (s *Store) AddRunnerLog(runnerID, level, message string) error {
	_, err := s.db.Exec(`
		INSERT INTO runner_logs (runner_id, level, message) VALUES (?, ?, ?)
	`, runnerID, level, message)
	return err
}

// GetRunnerLogs retrieves logs for a runner.
func (s *Store) GetRunnerLogs(runnerID string, since time.Time) ([]string, error) {
	rows, err := s.db.Query(`
		SELECT timestamp, level, message FROM runner_logs
		WHERE runner_id = ? AND timestamp >= ?
		ORDER BY timestamp
	`, runnerID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var logs []string
	for rows.Next() {
		var ts time.Time
		var level, message string
		if err := rows.Scan(&ts, &level, &message); err != nil {
			return nil, err
		}
		logs = append(logs, fmt.Sprintf("[%s] [%s] %s", ts.Format(time.RFC3339), level, message))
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

// CleanupOldData removes data older than retention periods.
func (s *Store) CleanupOldData(runnerLogDays, jobHistoryDays int) error {
	// Clean up old runner logs
	runnerCutoff := time.Now().AddDate(0, 0, -runnerLogDays)
	if _, err := s.db.Exec("DELETE FROM runner_logs WHERE timestamp < ?", runnerCutoff); err != nil {
		return err
	}

	// Clean up old completed jobs
	jobCutoff := time.Now().AddDate(0, 0, -jobHistoryDays)
	if _, err := s.db.Exec("DELETE FROM jobs WHERE completed_at IS NOT NULL AND completed_at < ?", jobCutoff); err != nil {
		return err
	}

	// Clean up old events
	if _, err := s.db.Exec("DELETE FROM events WHERE timestamp < ?", jobCutoff); err != nil {
		return err
	}

	return nil
}
