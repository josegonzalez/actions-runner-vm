package store

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

func TestEachJobTime(t *testing.T) {
	s := newTestStore(t)
	now := time.Now()
	east := time.FixedZone("", 5*60*60)
	insert := func(name, pool, status string, started, completed, result any) {
		mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, repository, status, started_at, completed_at, result) VALUES (1, ?, ?, ?, ?, ?, ?)`,
			pool, name, status, started, completed, result)
	}
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	insert("long", "a", "completed", ago(26*time.Hour), ago(23*time.Hour), "succeeded")
	insert("old", "a", "completed", ago(26*time.Hour), ago(25*time.Hour), "succeeded")
	insert("running", "a", "in_progress", ago(time.Hour), nil, nil)
	insert("inside", "b", "completed", ago(24*time.Hour).In(east), ago(24*time.Hour-time.Minute).In(east), "failed")
	insert("outside", "b", "completed", ago(25*time.Hour).In(east), ago(24*time.Hour+time.Minute).In(east), "failed")
	insert("no start", "a", "completed", nil, ago(time.Hour), "succeeded")
	insert("turned around", "a", "completed", ago(time.Hour), ago(2*time.Hour), "succeeded")
	insert("year 2300", "a", "completed", ago(time.Hour), time.Date(2300, 1, 1, 0, 0, 0, 0, time.UTC), "succeeded")
	insert("year 9999", "a", "completed", ago(time.Hour), time.Date(9999, 12, 1, 0, 0, 0, 0, time.UTC), "succeeded")
	insert("100 days", "a", "completed", ago(100*24*time.Hour), now, "succeeded")
	insert("too long", "a", "completed", ago(100*24*time.Hour+time.Second), now, "succeeded")
	insert("no result", "a", "completed", ago(2*time.Hour), ago(time.Hour), nil)
	insert("unknown", "a", JobUnknown, ago(time.Hour), nil, nil)
	insert("old unknown", "a", JobUnknown, ago(25*time.Hour), nil, nil)
	mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, status, started_at, completed_at, result) VALUES (1, 'b', 'completed', ?, ?, 'succeeded')`,
		ago(time.Minute), ago(time.Minute).Add(1234*time.Millisecond))

	for pool, want := range map[string][]string{
		"":     {" 1.234s", "100 days 2400h0m0s", "inside 1m0s", "long 3h0m0s", "no result ?", "no start ?", "too long ?", "turned around ?", "unknown ?", "year 2300 ?", "year 9999 ?"},
		"b":    {" 1.234s", "inside 1m0s"},
		"none": nil,
	} {
		var got []string
		if err := s.EachJobTime(context.Background(), ago(24*time.Hour), pool, func(j JobTime) {
			d := "?"
			if j.Known {
				d = j.Duration.String()
			}
			got = append(got, j.Repository+" "+d)
		}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Pool %q: expected %q, got %q", pool, want, got)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.EachJobTime(ctx, now, "", func(JobTime) {}); err == nil {
		t.Error("Expected an error after the context ended")
	}
}

func TestJobHistorySince(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	log := logging.New("error")
	open := func() *Store {
		t.Helper()
		s, err := NewLocked(path, log)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	check := func(s *Store, when string, want time.Time) {
		t.Helper()
		got, err := s.JobHistorySince()
		if err != nil || got.Sub(want).Abs() > 10*time.Second {
			t.Errorf("%s: expected about %v, got %v, %v", when, want, got, err)
		}
	}
	cleanup := func(s *Store, days int) {
		t.Helper()
		if err := s.CleanupOldData(context.Background(), 7, days); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()

	s := open()
	check(s, "new", now)
	first, _, _ := s.GetSetting(settingJobHistorySince)
	_ = s.Close()
	s = open()
	if again, _, _ := s.GetSetting(settingJobHistorySince); first == "" || again != first {
		t.Errorf("Expected the time to stay %q, got %q", first, again)
	}
	cleanup(s, 30)
	check(s, "after a cleanup that had nothing to delete", now)

	// A database of an older version
	if err := s.DeleteSetting(settingJobHistorySince); err != nil {
		t.Fatal(err)
	}
	for _, days := range []int{20, 10} {
		mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, status, completed_at) VALUES (1, 'p', 'completed', ?)`,
			now.AddDate(0, 0, -days).In(time.FixedZone("", 5*60*60)))
	}
	check(s, "before it is saved", now.AddDate(0, 0, -20))
	_ = s.Close()
	s = open()
	check(s, "older version", now.AddDate(0, 0, -20))

	cleanup(s, 15)
	check(s, "after a cleanup", now.AddDate(0, 0, -15))
	cleanup(s, 30)
	check(s, "after a raised retention", now.AddDate(0, 0, -15))

	// A saved time in the future does not count, but nothing replaces it. For the store, it
	// is the same whether the clock was ahead then or is behind now
	set := func(at time.Time) string {
		t.Helper()
		value := at.UTC().Format(time.RFC3339Nano)
		if err := s.SetSetting(settingJobHistorySince, value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	future := set(now.AddDate(3, 0, 0))
	check(s, "saved in the future", now.AddDate(0, 0, -10))
	_ = s.Close()
	s = open()
	cleanup(s, 15)
	cleanup(s, 5) // Deletes the job
	check(s, "saved in the future, without jobs", now)
	if saved, _, _ := s.GetSetting(settingJobHistorySince); saved != future {
		t.Errorf("Expected the saved time to stay %s, got %s", future, saved)
	}
	set(now.AddDate(0, 0, -20))
	check(s, "right again", now.AddDate(0, 0, -20))

	// An older version with jobs, started while the clock is behind
	mustExec(t, s, `INSERT INTO jobs (github_job_id, pool_id, status, completed_at) VALUES (1, 'p', 'completed', ?)`, now.AddDate(3, 0, 0))
	if err := s.DeleteSetting(settingJobHistorySince); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = open()
	check(s, "first job in the future", now)
	if saved, _, _ := s.GetSetting(settingJobHistorySince); saved < now.AddDate(2, 0, 0).Format(time.RFC3339Nano) {
		t.Errorf("Expected the end of the first job to be saved, got %s", saved)
	}

	if err := s.SetSetting(settingJobHistorySince, "bad"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JobHistorySince(); err == nil || !strings.Contains(err.Error(), "bad") {
		t.Errorf("Expected an error with the value, got %v", err)
	}
	cleanup(s, 15)
	check(s, "repaired", now.AddDate(0, 0, -15))
}
