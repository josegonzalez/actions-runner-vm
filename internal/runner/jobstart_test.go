package runner

import (
	"context"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// The message about a job can come long after it started.
func TestJobStartTime(t *testing.T) {
	now := time.Now()
	early, late := now.Add(-time.Hour), now.Add(-time.Minute)
	future := now.Add(time.Hour)
	const (
		none = iota // No start is stored
		reported
		received
	)
	tests := []struct {
		name                   string
		started, end, finished time.Time // Start in the first message, and in the last one with the end
		missed                 bool      // The message about the start did not arrive
		running, completed     int
	}{
		{"reported", early, early, late, false, reported, reported},
		{"only in the first message", early, time.Time{}, late, false, reported, reported},
		{"only in the last message", time.Time{}, early, late, false, received, reported},
		{"never reported", time.Time{}, time.Time{}, time.Time{}, false, received, received},
		{"in the future", future, time.Time{}, late, false, received, received},
		{"after the end", late, late, early, false, reported, reported},
		{"missed but reported", time.Time{}, early, late, true, none, reported},
		{"missed", time.Time{}, time.Time{}, late, true, none, none},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, s, _, _ := setupLifecycle(t)
			addStored(t, s, "r1", StateIdle, 0)
			event := types.JobEvent{RequestID: 5, RunnerName: "r1", StartedAt: tt.started}
			check := func(when string, want int, at time.Time) {
				t.Helper()
				job, err := s.GetJobByProviderID("", 5, store.JobMatch{})
				if err != nil || job == nil {
					t.Fatalf("Expected a job, got %v, %v", job, err)
				}
				got := job.StartedAt
				switch want {
				case none:
					if got.Valid {
						t.Errorf("%s: expected no start, got %v", when, got.Time)
					}
				case reported:
					if !got.Time.Equal(at) {
						t.Errorf("%s: expected the reported start %v, got %v", when, at, got)
					}
				case received:
					if got.Time.Before(now) || got.Time.After(time.Now()) {
						t.Errorf("%s: expected the time of the message, got %v", when, got)
					}
				}
			}

			if !tt.missed {
				if err := m.JobStarted(event); err != nil {
					t.Fatal(err)
				}
				check("running", tt.running, tt.started)
			}
			event.StartedAt, event.FinishedAt, event.Result = tt.end, tt.finished, "succeeded"
			for range 2 {
				if err := m.JobCompleted(context.Background(), event); err != nil {
					t.Fatal(err)
				}
				want := tt.end
				if want.IsZero() {
					want = tt.started
				}
				check("completed", tt.completed, want)
			}
			m.wg.Wait()
		})
	}
}

// The clock of the provider can be ahead, and a wrong end must not count for years.
func TestJobEndInTheFuture(t *testing.T) {
	const none = -1
	for name, tt := range map[string]struct {
		started, finished time.Duration // From now
		year              int           // Of the end, instead of finished
		ran               time.Duration
	}{
		"clock ahead":           {started: 57 * time.Minute, finished: time.Hour, ran: 3 * time.Minute},
		"clock ahead, long job": {started: -2 * time.Hour, finished: time.Hour, ran: 3 * time.Hour},
		"wrong end":             {started: -3 * time.Minute, year: 2300, ran: 3 * time.Minute},
		"very wrong end":        {started: -3 * time.Minute, year: 9999, ran: 3 * time.Minute},
		"both wrong":            {started: 1000 * time.Hour, year: 9999, ran: none},
	} {
		t.Run(name, func(t *testing.T) {
			m, s, _, _ := setupLifecycle(t)
			addStored(t, s, "r1", StateIdle, 0)
			now := time.Now()
			event := types.JobEvent{RequestID: 5, RunnerName: "r1", StartedAt: now.Add(tt.started), FinishedAt: now.Add(tt.finished), Result: "succeeded"}
			if tt.year != 0 {
				event.FinishedAt = time.Date(tt.year, 12, 1, 0, 0, 0, 0, time.UTC)
			}
			if err := m.JobCompleted(context.Background(), event); err != nil {
				t.Fatal(err)
			}
			m.wg.Wait()
			job, err := s.GetJobByProviderID("", 5, store.JobMatch{})
			if err != nil || job == nil {
				t.Fatalf("Expected a job, got %v, %v", job, err)
			}
			if end := job.CompletedAt.Time; end.Before(now) || end.After(time.Now()) {
				t.Errorf("Expected the time of the message as the end, got %v", end)
			}
			jobs := 0
			if err := s.EachJobTime(context.Background(), now.Add(-time.Minute), "", func(j store.JobTime) {
				jobs++
				if j.Known != (tt.ran != none) || j.Known && (j.Duration-tt.ran).Abs() > 10*time.Second {
					t.Errorf("Expected %v, got %+v", tt.ran, j)
				}
			}); err != nil || jobs != 1 {
				t.Errorf("Expected one job, got %d, %v", jobs, err)
			}
		})
	}
}
