package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

type job struct {
	provider, repository, pool string
	duration                   time.Duration // Without a start if it is 0
}

func setup(t *testing.T, jobs ...job) (*Reporter, *store.Store, *pool.Manager) {
	t.Helper()
	s, err := store.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	end := time.Now().Add(-time.Hour)
	for _, j := range jobs {
		stored := &store.Job{Provider: j.provider, GitHubJobID: 1, PoolID: j.pool, Repository: sql.NullString{String: j.repository, Valid: true}, QueuedAt: end}
		if err := s.CreateJob(stored); err != nil {
			t.Fatal(err)
		}
		stored.Status, stored.Result = "completed", sql.NullString{String: "succeeded", Valid: true}
		stored.StartedAt = sql.NullTime{Time: end.Add(-j.duration), Valid: j.duration != 0}
		stored.CompletedAt = sql.NullTime{Time: end, Valid: true}
		if err := s.UpdateJob(stored); err != nil {
			t.Fatal(err)
		}
	}
	pools := pool.NewManager([]config.PoolConfig{
		{Name: "linux", PricePerMinute: new(0.006)}, {Name: "free", PricePerMinute: new(0.0)}, {Name: "none"},
	}, s, logging.New("error"))
	return NewReporter(s, pools), s, pools
}

func entries(t *testing.T, r *Reporter, poolID string) string {
	t.Helper()
	report, err := r.Report(context.Background(), 24*time.Hour, poolID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(report.Usage)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReport(t *testing.T) {
	const s = time.Second
	tests := []struct {
		name string
		pool string
		jobs []job
		want string
	}{
		{"none", "", nil, `[]`},
		{"example", "", []job{{"", "o/r", "linux", 30 * s}, {"", "o/r", "linux", 60 * s}, {"", "o/r", "linux", 120 * s}, {"", "o/r", "linux", 0}},
			`[{"repository":"o/r","pool":"linux","jobs":4,"unknown":1,"minutes":3.5,"billed_minutes":4,"cost":0.024}]`},
		{"rounding", "", []job{{"", "a", "none", 60400 * time.Millisecond}, {"", "b", "none", 61 * s}, {"", "c", "none", s}, {"", "d", "none", 300 * time.Millisecond}},
			`[{"repository":"b","pool":"none","jobs":1,"unknown":0,"minutes":1.02,"billed_minutes":2},` +
				`{"repository":"a","pool":"none","jobs":1,"unknown":0,"minutes":1,"billed_minutes":1},` +
				`{"repository":"c","pool":"none","jobs":1,"unknown":0,"minutes":0.02,"billed_minutes":1},` +
				`{"repository":"d","pool":"none","jobs":1,"unknown":0,"minutes":0,"billed_minutes":1}]`},
		{"prices", "", []job{{"", "o/b", "linux", 180 * s}, {"", "o/a", "gone", 180 * s}, {"", "o/a", "free", 180 * s}, {"", "o/a", "none", 180 * s}},
			`[{"repository":"o/a","pool":"free","jobs":1,"unknown":0,"minutes":3,"billed_minutes":3,"cost":0},` +
				`{"repository":"o/a","pool":"gone","jobs":1,"unknown":0,"minutes":3,"billed_minutes":3},` +
				`{"repository":"o/a","pool":"none","jobs":1,"unknown":0,"minutes":3,"billed_minutes":3},` +
				`{"repository":"o/b","pool":"linux","jobs":1,"unknown":0,"minutes":3,"billed_minutes":3,"cost":0.018}]`},
		{"providers and pool", "none", []job{{"github", "o/r", "none", 60 * s}, {"gitea", "o/r", "none", 60 * s}, {"", "o/r", "linux", 60 * s}},
			`[{"repository":"o/r","pool":"none","jobs":2,"unknown":0,"minutes":2,"billed_minutes":2}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, _, _ := setup(t, tt.jobs...)
			if got := entries(t, r, tt.pool); got != tt.want {
				t.Errorf("Expected %s, got %s", tt.want, got)
			}
		})
	}
}

func TestReport_ReloadedPrice(t *testing.T) {
	r, _, pools := setup(t, job{"", "o/r", "linux", time.Minute})
	pools.Reload([]config.PoolConfig{{Name: "linux", PricePerMinute: new(0.5)}})
	if got, want := entries(t, r, ""), `[{"repository":"o/r","pool":"linux","jobs":1,"unknown":0,"minutes":1,"billed_minutes":1,"cost":0.5}]`; got != want {
		t.Errorf("Expected %s, got %s", want, got)
	}
}

func TestTotal(t *testing.T) {
	r, _, _ := setup(t, job{"", "a", "linux", 90 * time.Second}, job{"", "b", "linux", time.Second}, job{"", "c", "none", time.Second}, job{"", "c", "none", 0})
	report, err := r.Report(context.Background(), time.Hour*2, "")
	if err != nil {
		t.Fatal(err)
	}
	got := report.Total()
	if got.Jobs != 4 || got.Unknown != 1 || got.Minutes != 1.53 || got.BilledMinutes != 4 || got.Cost == nil || *got.Cost != 0.018 {
		t.Errorf("Unexpected total %+v", got)
	}
	if got := (&Report{Usage: []Usage{{Jobs: 1}}}).Total(); got.Cost != nil {
		t.Errorf("Expected no cost without a price, got %v", *got.Cost)
	}
}

func TestReport_CoveredSince(t *testing.T) {
	r, s, _ := setup(t)
	now := time.Now()
	if err := s.CleanupOldData(context.Background(), 7, 7); err != nil {
		t.Fatal(err)
	}
	check := func(days int, want time.Time) {
		t.Helper()
		report, err := r.Report(context.Background(), time.Duration(days)*24*time.Hour, "")
		if err != nil {
			t.Fatal(err)
		}
		if since := now.AddDate(0, 0, -days); report.Since.Sub(since).Abs() > 2*time.Hour {
			t.Errorf("Expected since to be about %v, got %v", since, report.Since)
		}
		if report.CoveredSince.Sub(want).Abs() > time.Minute {
			t.Errorf("Expected covered_since to be about %v, got %v", want, report.CoveredSince)
		}
	}
	check(7, now) // A new database
	if err := s.SetSetting("job_history_since", now.Add(-72*time.Hour).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	check(7, now.Add(-72*time.Hour))
	check(1, now.Add(-24*time.Hour))
}

// Some of the jobs from before covered_since can still be stored.
func TestReport_OnlyCoveredJobs(t *testing.T) {
	r, s, _ := setup(t, job{"", "o/r", "none", time.Minute}) // Ended an hour ago
	for ago, want := range map[time.Duration]int{30 * time.Minute: 0, 2 * time.Hour: 1} {
		if err := s.SetSetting("job_history_since", time.Now().Add(-ago).UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		report, err := r.Report(context.Background(), 24*time.Hour, "")
		if err != nil || len(report.Usage) != want {
			t.Errorf("Expected %d entries, got %+v, %v", want, report, err)
		}
	}
}

// Impossible times must not end up in the sums.
func TestReport_ImpossibleTimes(t *testing.T) {
	r, s, _ := setup(t, job{"", "o/r", "linux", time.Minute}, job{"", "o/r", "linux", time.Minute}, job{"", "o/r", "linux", time.Minute})
	for id, year := range map[int]int{1: 2300, 2: 9999} {
		if _, err := s.DB().Exec("UPDATE jobs SET completed_at = ? WHERE id = ?", time.Date(year, 12, 1, 0, 0, 0, 0, time.UTC), id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetSetting("job_history_since", "2020-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if got, want := entries(t, r, ""), `[{"repository":"o/r","pool":"linux","jobs":3,"unknown":2,"minutes":1,"billed_minutes":1,"cost":0.006}]`; got != want {
		t.Errorf("Expected %s, got %s", want, got)
	}
}

func TestReport_OneAtATime(t *testing.T) {
	r, _, _ := setup(t)
	r.wait = 10 * time.Millisecond
	r.running <- struct{}{}
	if _, err := r.Report(context.Background(), time.Hour, ""); !errors.Is(err, ErrBusy) {
		t.Errorf("Expected ErrBusy, got %v", err)
	}
	r.wait = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Report(ctx, time.Hour, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("Expected the error of the context, got %v", err)
	}
	time.AfterFunc(20*time.Millisecond, func() { <-r.running })
	if _, err := r.Report(context.Background(), time.Hour, ""); err != nil {
		t.Errorf("Expected the report after the other one ended, got %v", err)
	}
}
