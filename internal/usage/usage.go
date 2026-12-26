// Package usage adds up how long the jobs of each repository ran, and what that would have
// cost elsewhere.
package usage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// DefaultPeriod is how far back a report goes if nothing else is asked for.
const DefaultPeriod = 30 * 24 * time.Hour

// maxWait is how long a report waits for others.
const maxWait = 10 * time.Second

// ErrBusy means that other reports took too long.
var ErrBusy = errors.New("another usage report is being made, try again")

// Report is how much the jobs that ended since a time used.
type Report struct {
	Since time.Time `json:"since"`
	// CoveredSince is later than Since if arvm does not have the jobs before it
	CoveredSince time.Time `json:"covered_since"`
	Usage        []Usage   `json:"usage"`
}

// Usage is what the jobs of a repository used in a pool. Keep it in sync with Usage in
// pkg/client.
type Usage struct {
	Repository string `json:"repository"` // Empty if it is not known
	Pool       string `json:"pool"`
	Jobs       int    `json:"jobs"`
	// Unknown counts the jobs whose duration is not known. They have no minutes
	Unknown int     `json:"unknown"`
	Minutes float64 `json:"minutes"`
	// BilledMinutes has each job rounded up to a whole minute
	BilledMinutes int64 `json:"billed_minutes"`
	// Cost is nil if the pool has no price
	Cost *float64 `json:"cost,omitempty"`

	seconds int64
}

// Total adds up all entries. Its cost is nil if none of them has one.
func (r *Report) Total() Usage {
	var total Usage
	for _, u := range r.Usage {
		total.Jobs += u.Jobs
		total.Unknown += u.Unknown
		total.seconds += u.seconds
		total.BilledMinutes += u.BilledMinutes
		if u.Cost != nil {
			if total.Cost == nil {
				total.Cost = new(float64)
			}
			*total.Cost = round(*total.Cost+*u.Cost, 4)
		}
	}
	total.Minutes = minutes(total.seconds)
	return total
}

// Reporter makes reports, one at a time, since each one reads the whole job history.
type Reporter struct {
	store   *store.Store
	pools   *pool.Manager
	running chan struct{} // Has an element while a report is made
	wait    time.Duration
}

// NewReporter returns a reporter that uses the present prices of the pools.
func NewReporter(s *store.Store, pools *pool.Manager) *Reporter {
	return &Reporter{store: s, pools: pools, running: make(chan struct{}, 1), wait: maxWait}
}

// Report returns the usage in a period that ends now, with the most minutes first. An empty
// poolID stands for all pools. It returns ErrBusy if other reports take too long.
func (r *Reporter) Report(ctx context.Context, period time.Duration, poolID string) (*Report, error) {
	if err := r.start(ctx); err != nil {
		return nil, err
	}
	defer func() { <-r.running }()

	history, err := r.store.JobHistorySince()
	if err != nil {
		return nil, err
	}
	report := &Report{Since: time.Now().Add(-period).UTC().Truncate(time.Second), Usage: []Usage{}}
	report.CoveredSince = report.Since
	if history = history.UTC().Truncate(time.Second); history.After(report.Since) {
		report.CoveredSince = history
	}

	type key struct{ repository, pool string }
	entries := make(map[key]*Usage)
	err = r.store.EachJobTime(ctx, report.CoveredSince, poolID, func(job store.JobTime) {
		k := key{job.Repository, job.PoolID}
		u := entries[k]
		if u == nil {
			u = &Usage{Repository: job.Repository, Pool: job.PoolID}
			entries[k] = u
		}
		u.add(job)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to add up the jobs: %w", err)
	}

	prices := make(map[string]*float64)
	for _, p := range r.pools.Snapshot() {
		prices[p.Config.Name] = p.Config.PricePerMinute
	}
	for _, u := range entries {
		u.Minutes = minutes(u.seconds)
		if price := prices[u.Pool]; price != nil {
			u.Cost = new(round(float64(u.BilledMinutes)**price, 4))
		}
		report.Usage = append(report.Usage, *u)
	}
	slices.SortFunc(report.Usage, func(a, b Usage) int {
		return cmp.Or(cmp.Compare(b.seconds, a.seconds), cmp.Compare(a.Repository, b.Repository), cmp.Compare(a.Pool, b.Pool))
	})
	return report, nil
}

// start waits until no other report is made.
func (r *Reporter) start(ctx context.Context) error {
	timeout := time.NewTimer(r.wait)
	defer timeout.Stop()
	select {
	case r.running <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timeout.C:
		return ErrBusy
	}
}

// add counts a job. It rounds to whole seconds first, so that a few milliseconds do not
// make another minute.
func (u *Usage) add(job store.JobTime) {
	u.Jobs++
	if !job.Known {
		u.Unknown++
		return
	}
	seconds := int64(job.Duration.Round(time.Second) / time.Second)
	u.seconds += seconds
	u.BilledMinutes += max((seconds+59)/60, 1)
}

func minutes(seconds int64) float64 { return round(float64(seconds)/60, 2) }

// round rounds to a number of decimals.
func round(v float64, decimals int) float64 {
	scale := math.Pow10(decimals)
	return math.Round(v*scale) / scale
}
