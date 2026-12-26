// Command dashboard-screenshots serves the web dashboard with sample runners,
// pools, jobs and tokens, for the screenshots in docs/images/dashboard. It
// needs no backend or GitHub App. It writes an admin token to
// <dir>/admin-token.
//
// Usage: go run ./scripts/dashboard-screenshots <dir> <listen>
package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/api"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func ns(s string) sql.NullString  { return sql.NullString{String: s, Valid: s != ""} }
func nt(t time.Time) sql.NullTime { return sql.NullTime{Time: t, Valid: true} }

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: dashboard-screenshots <dir> <listen>")
		os.Exit(2)
	}
	dir, listen := os.Args[1], os.Args[2]
	must(os.MkdirAll(dir, 0o755))
	s, err := store.New(filepath.Join(dir, "state.db"))
	must(err)

	pools := []config.PoolConfig{
		{Name: "linux-large", Backend: "orbstack-local", Labels: []string{"self-hosted", "linux", "x64", "large"}, MaxRunners: 10, PricePerMinute: new(0.012)},
		{Name: "linux-small", Backend: "orbstack-local", Labels: []string{"self-hosted", "linux", "x64", "small"}, MaxRunners: 20, PricePerMinute: new(0.006)},
		{Name: "pi-arm64", Backend: "pi1", Labels: []string{"self-hosted", "linux", "arm64"}, MaxRunners: 2, Enabled: new(false)},
	}

	now := time.Now()
	type rs struct {
		id, name, pool, backend, state, errMsg string
		job                                    int64
		age                                    time.Duration
	}
	runners := []rs{
		{"r-7f3a2c", "arvm-linux-large-7f3a2c", "linux-large", "orbstack", "busy", "", 41822931, 14 * time.Minute},
		{"r-91be04", "arvm-linux-large-91be04", "linux-large", "orbstack", "busy", "", 41822977, 9 * time.Minute},
		{"r-c40d1e", "arvm-linux-large-c40d1e", "linux-large", "orbstack", "idle", "", 0, 3 * time.Minute},
		{"r-0a8f55", "arvm-linux-small-0a8f55", "linux-small", "orbstack", "busy", "", 41823102, 6 * time.Minute},
		{"r-5d21b9", "arvm-linux-small-5d21b9", "linux-small", "orbstack", "provisioning", "", 0, 40 * time.Second},
		{"r-e6c713", "arvm-linux-small-e6c713", "linux-small", "orbstack", "failed", "provision runner: create instance: orb create: image ubuntu:24.10 not found", 0, 27 * time.Minute},
		{"r-2b94fa", "arvm-pi-arm64-2b94fa", "pi-arm64", "incus-container", "idle", "", 0, 52 * time.Minute},
	}
	created := map[string]time.Time{}
	for _, x := range runners {
		at := now.Add(-x.age)
		created[x.id] = at
		r := &store.Runner{ID: x.id, Name: x.name, PoolID: x.pool, BackendType: x.backend, State: x.state, CreatedAt: at, UpdatedAt: at}
		must(s.CreateRunner(r))
		// No GitHub runner ID, so that logs never read from an instance.
		if x.state != "failed" {
			r.InstanceID = ns(x.name)
		}
		r.ErrorMessage = ns(x.errMsg)
		r.StartedAt = nt(at.Add(20 * time.Second))
		if x.state == "idle" || x.state == "busy" {
			r.RegisteredAt = nt(at.Add(45 * time.Second))
		}
		if x.job != 0 {
			r.BusyAt = nt(at.Add(time.Minute))
			r.CurrentJobID = sql.NullInt64{Int64: x.job, Valid: true}
		}
		must(s.UpdateRunner(r))
	}

	type ls struct {
		runner, level, message string
		after                  time.Duration
	}
	logs := []ls{
		{"r-7f3a2c", "info", "creating instance arvm-linux-large-7f3a2c from ubuntu:22.04", 0},
		{"r-7f3a2c", "info", "instance started", 18 * time.Second},
		{"r-7f3a2c", "info", "installing the Actions runner 2.339.1", 20 * time.Second},
		{"r-7f3a2c", "info", "registered with GitHub as arvm-linux-large-7f3a2c", 44 * time.Second},
		{"r-7f3a2c", "info", "starting the Actions runner", 45 * time.Second},
		{"r-7f3a2c", "info", "job 41822931 started: acme/api build / test (ubuntu, go 1.25)", time.Minute},
		{"r-e6c713", "info", "creating instance arvm-linux-small-e6c713 from ubuntu:24.10", 0},
		{"r-e6c713", "error", "orb create: image ubuntu:24.10 not found", 3 * time.Second},
	}
	for _, l := range logs {
		_, err := s.DB().Exec(`INSERT INTO runner_logs (runner_id, timestamp, level, message) VALUES (?, ?, ?, ?)`,
			l.runner, created[l.runner].Add(l.after).UTC(), l.level, l.message)
		must(err)
	}

	type js struct {
		gid                   int64
		runner, pool, repo    string
		workflow, job, status string
		result                string
		age                   time.Duration
		usage                 []int64 // CPU seconds, MB of memory and MB of disk
	}
	jobs := []js{
		{41822931, "r-7f3a2c", "linux-large", "acme/api", "build", "test (ubuntu, go 1.25)", "in_progress", "", 13 * time.Minute, nil},
		{41822977, "r-91be04", "linux-large", "acme/api", "build", "integration", "in_progress", "", 8 * time.Minute, nil},
		{41823102, "r-0a8f55", "linux-small", "acme/web", "ci", "lint", "in_progress", "", 5 * time.Minute, nil},
		{41820455, "", "linux-small", "acme/web", "ci", "unit", "completed", "success", 47 * time.Minute, []int64{960, 2950, 4100}},
		{41819812, "", "linux-large", "acme/api", "release", "publish", "completed", "success", 2 * time.Hour, []int64{2100, 6210, 8930}},
		{41818090, "", "linux-small", "acme/docs", "deploy", "build-site", "completed", "failure", 5 * time.Hour, []int64{420, 1180, 640}},
		{41815533, "", "pi-arm64", "acme/firmware", "build", "arm64", "completed", "success", 9 * time.Hour, []int64{1980, 3420, 5270}},
	}
	for _, x := range jobs {
		q := now.Add(-x.age)
		j := &store.Job{GitHubJobID: x.gid, GitHubRunID: sql.NullInt64{Int64: x.gid / 10, Valid: true}, PoolID: x.pool, Repository: ns(x.repo), WorkflowName: ns(x.workflow), JobName: ns(x.job), Labels: ns(`["self-hosted","linux"]`), Status: x.status, QueuedAt: q}
		must(s.CreateJob(j))
		j.RunnerID = ns(x.runner)
		j.AssignedAt = nt(q.Add(30 * time.Second))
		j.StartedAt = nt(q.Add(time.Minute))
		if x.status == "completed" {
			j.CompletedAt = nt(q.Add(11 * time.Minute))
			j.Result = ns(x.result)
		}
		must(s.UpdateJob(j))
		if x.usage != nil {
			number := func(mb int64) sql.NullInt64 { return sql.NullInt64{Int64: mb << 20, Valid: true} }
			_, err := s.DB().Exec("UPDATE jobs SET cpu_seconds = ?, memory_peak_bytes = ?, disk_end_bytes = ? WHERE id = ?",
				x.usage[0], number(x.usage[1]), number(x.usage[2]), j.ID)
			must(err)
		}
	}

	// Older jobs, only for the usage
	for i, x := range []struct {
		pool, repo string
		jobs       int
		duration   time.Duration
	}{
		{"linux-large", "acme/api", 212, 412 * time.Second},
		{"linux-small", "acme/web", 340, 95 * time.Second},
		{"linux-small", "acme/api", 118, 51 * time.Second},
		{"linux-small", "acme/docs", 41, 134 * time.Second},
		{"pi-arm64", "acme/firmware", 26, 1130 * time.Second},
	} {
		for n := range x.jobs {
			end := now.AddDate(0, 0, -8-n%20)
			j := &store.Job{GitHubJobID: int64(41000000 + i*1000 + n), PoolID: x.pool, Repository: ns(x.repo), Status: "completed", QueuedAt: end.Add(-x.duration)}
			must(s.CreateJob(j))
			j.StartedAt, j.CompletedAt, j.Result = nt(end.Add(-x.duration+time.Duration(n%9)*time.Second)), nt(end), ns("succeeded")
			if n%50 == 49 {
				j.StartedAt = sql.NullTime{}
			}
			must(s.UpdateJob(j))
		}
	}
	must(s.SetSetting("job_history_since", now.AddDate(0, -3, 0).UTC().Format(time.RFC3339)))

	_, admin, err := s.CreateToken("ops-laptop", []string{"admin"}, 0)
	must(err)
	_, _, err = s.CreateToken("grafana", []string{"read"}, 0)
	must(err)
	_, _, err = s.CreateToken("deploy-bot", []string{"write"}, 90*24*time.Hour)
	must(err)
	must(os.WriteFile(filepath.Join(dir, "admin-token"), []byte(admin), 0o600))

	log := logging.New("warn")
	poolMgr := pool.NewManager(pools, s, log)
	runnerMgr := runner.NewManager(s, nil, runner.Providers{}, poolMgr, runner.Options{}, log)
	disp := dispatcher.New(100, runnerMgr, poolMgr, log)
	cfg := config.APIConfig{Listen: listen, Auth: config.AuthConfig{Mode: "optional"}}
	cfg.Dashboard.Enabled = true
	srv := api.NewServer(cfg, s, runnerMgr, poolMgr, disp, metrics.New(), log)
	runURL, err := github.RunURLs(config.GitHubConfig{})
	must(err)
	srv.LinkRuns(runURL)
	l, err := srv.Listen()
	must(err)
	fmt.Printf("listening on http://%s/\n", listen)
	must(srv.Serve(l))
}
