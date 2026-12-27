package server

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// syncBuffer can be written and read at the same time.
type syncBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// reloadTest is a running server whose configuration a test can change.
type reloadTest struct {
	srv     *Server
	signals chan os.Signal
	log     *syncBuffer
	files   chan func() (*config.Config, error) // What each reload reads
	stop    func()
}

func startReloads(t *testing.T, parts *recorder) *reloadTest {
	t.Helper()
	return startSlowReloads(t, parts, time.Hour)
}

// startSlowReloads is startReloads with another time until reading takes long.
func startSlowReloads(t *testing.T, parts *recorder, slow time.Duration) *reloadTest {
	t.Helper()
	rt := &reloadTest{log: &syncBuffer{}, signals: make(chan os.Signal, 1), files: make(chan func() (*config.Config, error), 10)}
	like := newTestServer(t, "127.0.0.1:0")
	if err := like.store.Close(); err != nil {
		t.Fatal(err)
	}
	like.cfg.Global.LogLevel = "info"
	// As in a configuration that was loaded. With 0 days, the first cleanup, which can be
	// late, would delete all that a test adds
	like.cfg.Logging.RunnerLogs.RetentionDays, like.cfg.Logging.JobHistory.RetentionDays = 30, 30
	srv, err := New(like.cfg, logging.NewWithOutput("info", rt.log))
	if err != nil {
		t.Fatal(err)
	}
	rt.srv = srv
	srv.leftoverBackends = nil
	parts.use(srv)
	loaded := *like.cfg
	srv.ReloadOn(rt.signals, &loaded, func() (*config.Config, error) { return (<-rt.files)() })
	if srv.reload.slow != 10*time.Second {
		t.Errorf("Expected a warning after 10 seconds, got %s", srv.reload.slow)
	}
	srv.reload.slow = slow

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	stopped := false
	rt.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-result:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(30 * time.Second):
			t.Error("Expected Run to return")
		}
	}
	t.Cleanup(rt.stop)
	return rt
}

// changed returns the configuration of the server with a change.
func (rt *reloadTest) changed(change func(cfg *config.Config)) func() (*config.Config, error) {
	return func() (*config.Config, error) {
		cfg := *rt.srv.cfg
		cfg.Pools = append([]config.PoolConfig{}, cfg.Pools...)
		change(&cfg)
		return &cfg, nil
	}
}

func (rt *reloadTest) reload(t *testing.T, file func() (*config.Config, error)) {
	t.Helper()
	before := strings.Count(rt.log.String(), "eload")
	rt.files <- file
	rt.signals <- syscall.SIGHUP
	rt.waitFor(t, func() bool { return strings.Count(rt.log.String(), "eload") > before })
}

func (rt *reloadTest) waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("Timed out, the log is:\n%s", rt.log)
		}
	}
}

func TestReload(t *testing.T) {
	rt := startReloads(t, &recorder{})
	name := rt.srv.cfg.Pools[0].Name
	larger := func(cfg *config.Config) {
		cfg.Pools[0].MaxRunners, cfg.Pools[0].MinRunners = 7, 2
		cfg.Pools[0].PricePerMinute = new(0.006)
		cfg.Global.MaxConcurrentRunners = 3
		cfg.Logging.RunnerLogs.RetentionDays, cfg.Logging.JobHistory.RetentionDays = 1, 2
	}
	check := func(maxRunners, minRunners, days int) {
		t.Helper()
		if p := rt.srv.poolMgr.Get(name).Config; p.MaxRunners != maxRunners || p.MinRunners != minRunners {
			t.Errorf("Expected the limits %d and %d, got %d and %d", maxRunners, minRunners, p.MaxRunners, p.MinRunners)
		}
		got := &rt.srv.cfg.Logging
		if reloaded := rt.srv.retention.Load(); reloaded != nil {
			got = reloaded
		}
		if got.RunnerLogs.RetentionDays != days {
			t.Errorf("Expected to keep logs for %d days, got %d", days, got.RunnerLogs.RetentionDays)
		}
	}
	old := rt.srv.cfg.Pools[0]
	days := rt.srv.cfg.Logging.RunnerLogs.RetentionDays

	// Nothing changes with a mistake, or with a setting that needs a restart
	rt.reload(t, func() (*config.Config, error) { return nil, errors.New("invalid config: line 3") })
	check(old.MaxRunners, old.MinRunners, days)
	rt.reload(t, rt.changed(func(cfg *config.Config) {
		larger(cfg)
		cfg.GitHub.PrivateKey, cfg.Pools[0].Instance.Image = "secret-2", "other"
	}))
	check(old.MaxRunners, old.MinRunners, days)
	for _, want := range []string{"invalid config: line 3", "github.private_key", "pools[" + name + "].instance.image", "stay as they were"} {
		if !strings.Contains(rt.log.String(), want) {
			t.Errorf("Expected %q in the log:\n%s", want, rt.log)
		}
	}
	if strings.Contains(rt.log.String(), "secret-2") || strings.Contains(rt.log.String(), rt.srv.cfg.GitHub.PrivateKey) {
		t.Errorf("Expected no secret in the log:\n%s", rt.log)
	}

	rt.reload(t, rt.changed(larger))
	rt.waitFor(t, func() bool { return rt.srv.retention.Load() != nil })
	check(7, 2, 1)
	if capacity, err := rt.srv.dispatcher.Capacity(rt.srv.poolMgr.Groups()[0]); err != nil || capacity != 3 {
		t.Errorf("Expected room for 3 runners, got %d, %v", capacity, err)
	}
	if want := `"setting":"pools[` + name + `].max_runners","old":`; strings.Count(rt.log.String(), want) != 1 || !strings.Contains(rt.log.String(), `"new":7`) {
		t.Errorf("Expected the setting with its values once in the log:\n%s", rt.log)
	}

	if price := rt.srv.poolMgr.Get(name).Config.PricePerMinute; price == nil || *price != 0.006 || !strings.Contains(rt.log.String(), `price_per_minute","old":null,"new":0.006`) {
		t.Errorf("Expected the new price, also in the log:\n%s", rt.log)
	}

	// The next one compares with the new settings
	rt.reload(t, rt.changed(larger))
	if !strings.Contains(rt.log.String(), "nothing changed") {
		t.Errorf("Expected that nothing changed:\n%s", rt.log)
	}
	rt.reload(t, rt.changed(func(*config.Config) {}))
	rt.waitFor(t, func() bool { return rt.srv.poolMgr.Get(name).Config.MaxRunners == old.MaxRunners })
}

// The level also applies to the loggers that the parts of the server already have.
func TestReload_LogLevel(t *testing.T) {
	rt := startReloads(t, &recorder{})
	part := rt.srv.log.WithComponent("listener")
	level := func(level string) func() (*config.Config, error) {
		return rt.changed(func(cfg *config.Config) { cfg.Global.LogLevel = level })
	}
	part.Debug().Msg("first")
	rt.reload(t, level("debug"))
	rt.waitFor(t, func() bool { part.Debug().Msg("second"); return strings.Contains(rt.log.String(), "second") })
	rt.reload(t, level("error"))
	rt.waitFor(t, func() bool {
		before := len(rt.log.String())
		part.Info().Msg("third")
		return len(rt.log.String()) == before
	})
	if text := rt.log.String(); strings.Contains(text, "first") || !strings.Contains(text, `"old":"debug","new":"error"`) {
		t.Errorf("Expected the change to error, but not the first message:\n%s", text)
	}
}

// A pool that a command disabled stays disabled.
func TestReload_KeepsStates(t *testing.T) {
	rt := startReloads(t, &recorder{})
	name := rt.srv.cfg.Pools[0].Name
	rt.waitFor(t, func() bool { return strings.Contains(rt.log.String(), "Server started") })
	if err := rt.srv.poolMgr.Disable(name); err != nil {
		t.Fatal(err)
	}
	rt.reload(t, rt.changed(func(cfg *config.Config) { cfg.Pools[0].MaxRunners = 9 }))
	rt.waitFor(t, func() bool { return rt.srv.poolMgr.Get(name).Config.MaxRunners == 9 })
	if rt.srv.poolMgr.Get(name).Enabled {
		t.Error("Expected the pool to stay disabled")
	}
}

// Signals during a reload lead to one more, and none keeps arvm from stopping.
func TestReload_Blocked(t *testing.T) {
	rt := startReloads(t, &recorder{})
	reading, release := make(chan struct{}), make(chan struct{})
	rt.files <- func() (*config.Config, error) {
		close(reading)
		<-release
		return nil, errors.New("first")
	}
	rt.signals <- syscall.SIGHUP
	<-reading
	for range 2 { // As signal.Notify sends them
		select {
		case rt.signals <- syscall.SIGHUP:
		default:
		}
	}
	rt.files <- func() (*config.Config, error) { return nil, errors.New("second") }
	close(release)
	rt.waitFor(t, func() bool { return strings.Contains(rt.log.String(), "second") })
	if len(rt.signals) != 0 {
		t.Error("Expected one more reload for both signals")
	}

	again := make(chan struct{})
	rt.files <- func() (*config.Config, error) {
		close(again)
		<-t.Context().Done()
		return nil, errors.New("third")
	}
	rt.signals <- syscall.SIGHUP
	<-again
	rt.stop()
	if strings.Contains(rt.log.String(), "third") {
		t.Errorf("Expected no reload after the end:\n%s", rt.log)
	}
}

// The log says so while reading a file takes long, once for each reload.
func TestReload_Slow(t *testing.T) {
	const long = "takes long"
	rt := startSlowReloads(t, &recorder{}, 20*time.Millisecond)
	release := make(chan struct{})
	rt.files <- func() (*config.Config, error) { <-release; return nil, errors.New("late") }
	rt.signals <- syscall.SIGHUP
	rt.waitFor(t, func() bool { return strings.Contains(rt.log.String(), long) })
	time.Sleep(60 * time.Millisecond)
	if text := rt.log.String(); strings.Count(text, long) != 1 || strings.Contains(text, "late") {
		t.Errorf("Expected one warning, got:\n%s", text)
	}
	close(release)
	rt.waitFor(t, func() bool { return strings.Contains(rt.log.String(), "late") })

	rt.reload(t, rt.changed(func(cfg *config.Config) { cfg.Pools[0].MaxRunners = 9 }))
	rt.waitFor(t, func() bool { return rt.srv.poolMgr.Get(rt.srv.cfg.Pools[0].Name).Config.MaxRunners == 9 })
}

func TestReload_KeepFailed(t *testing.T) {
	const warning = "Kept machines can leave no room for jobs"
	rt := startReloads(t, &recorder{})
	name := rt.srv.cfg.Pools[0].Name
	for _, tt := range []struct {
		keep     string
		places   int
		warnings int // So far
	}{{"30m", 5, 0}, {"1h", 1, 1}, {"", 1, 1}} {
		rt.reload(t, rt.changed(func(cfg *config.Config) {
			cfg.Global.MaxConcurrentRunners = 10
			cfg.Pools[0].KeepFailed, cfg.Pools[0].MaxRunners = tt.keep, tt.places
		}))
		rt.waitFor(t, func() bool {
			return rt.srv.poolMgr.Get(name).Config.KeepFailed == tt.keep && strings.Count(rt.log.String(), warning) == tt.warnings
		})
	}
	rt.stop()
	if text := rt.log.String(); strings.Count(text, warning) != 1 {
		t.Errorf("Expected one warning, got:\n%s", text)
	}
}

// The cleanup that runs already uses the new times.
func TestReload_Retention(t *testing.T) {
	rt := startReloads(t, &recorder{})
	keep := func(days int) {
		t.Helper()
		rt.reload(t, rt.changed(func(cfg *config.Config) {
			cfg.Logging.RunnerLogs.RetentionDays, cfg.Logging.JobHistory.RetentionDays = days, days
		}))
		rt.waitFor(t, func() bool { r := rt.srv.retention.Load(); return r != nil && r.JobHistory.RetentionDays == days })
	}
	defer rt.srv.startCleanup(t.Context(), 5*time.Millisecond)()
	db := rt.srv.store.DB()
	for _, days := range []int{10, 40} {
		at := time.Now().AddDate(0, 0, -days)
		if _, err := db.Exec("INSERT INTO jobs (github_job_id, pool_id, status, completed_at) VALUES (?, 'p1', 'completed', ?)", days, at); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO runner_logs (runner_id, message, timestamp) VALUES ('r1', 'text', ?)", at); err != nil {
			t.Fatal(err)
		}
	}
	left := func() (jobs, logs int) {
		if err := db.QueryRow("SELECT (SELECT COUNT(*) FROM jobs), (SELECT COUNT(*) FROM runner_logs)").Scan(&jobs, &logs); err != nil {
			t.Fatal(err)
		}
		return jobs, logs
	}
	wantLeft := func(want int) {
		t.Helper()
		rt.waitFor(t, func() bool { jobs, logs := left(); return jobs == want && logs == want })
	}
	wantLeft(1) // Only those that are 40 days old are gone
	keep(5)
	wantLeft(0)
}

// A signal during the start waits until the server runs.
func TestReload_DuringStart(t *testing.T) {
	parts := &slowBackends{recordingBackends{&recorder{}}, make(chan struct{})}
	like := newTestServer(t, "127.0.0.1:0")
	parts.use(like)
	like.backends = parts
	log := &syncBuffer{}
	like.log = logging.NewWithOutput("info", log)
	signals := make(chan os.Signal, 1)
	read := make(chan struct{}, 1)
	like.ReloadOn(signals, like.cfg, func() (*config.Config, error) { read <- struct{}{}; return like.cfg, nil })
	signals <- syscall.SIGHUP
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- like.Run(ctx) }()
	select {
	case <-read:
		t.Error("Expected no reload during the start")
	case <-time.After(50 * time.Millisecond):
	}
	close(parts.ready)
	select {
	case <-read:
	case <-time.After(20 * time.Second):
		t.Error("Expected a reload after the start")
	}
	cancel()
	if err := <-result; err != nil {
		t.Error(err)
	}
}

type slowBackends struct {
	recordingBackends
	ready chan struct{}
}

func (b *slowBackends) Initialize(ctx context.Context) error {
	<-b.ready
	return b.recordingBackends.Initialize(ctx)
}

// Everything that reads the numbers can run at the same time.
func TestReload_Concurrent(t *testing.T) {
	rt := startReloads(t, &recorder{})
	stop := rt.srv.startCleanup(t.Context(), time.Millisecond)
	defer stop()
	group := rt.srv.poolMgr.Groups()[0]
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() {
		for ctx.Err() == nil {
			if _, err := rt.srv.dispatcher.Capacity(group); err != nil {
				t.Error(err)
			}
			if err := rt.srv.dispatcher.Converge(ctx, group, dispatcher.Demand{}, nil); err != nil {
				t.Error(err)
			}
		}
	})
	for i := range 20 {
		rt.reload(t, rt.changed(func(cfg *config.Config) {
			cfg.Pools[0].MaxRunners, cfg.Global.MaxConcurrentRunners = i+10, i+100
			cfg.Logging.JobHistory.RetentionDays = i + 1
		}))
	}
	cancel()
	wg.Wait()
	rt.waitFor(t, func() bool {
		capacity, err := rt.srv.dispatcher.Capacity(group)
		return err == nil && capacity == 29
	})
}

// A deleted runner wakes all listeners, unless the setting is off.
func TestReload_FastRefill(t *testing.T) {
	rt := startReloads(t, &recorder{})
	if len(rt.srv.refill.wakes) != 1 { // The server was made with one listener
		t.Fatalf("Expected to wake one listener, got %d", len(rt.srv.refill.wakes))
	}
	for _, on := range []bool{false, true} {
		rt.reload(t, rt.changed(func(cfg *config.Config) { cfg.Global.FastRefill = &on }))
		rt.waitFor(t, func() bool { return rt.srv.refill.on.Load() == on })
	}
}

func TestNew_FastRefill(t *testing.T) {
	for _, on := range []bool{true, false} {
		like := newTestServer(t, "")
		if err := like.store.Close(); err != nil {
			t.Fatal(err)
		}
		like.cfg.Global.FastRefill = &on
		like.cfg.Gitea, like.cfg.Pools = testGitea(), append(like.cfg.Pools, giteaPool("g"))
		srv, err := New(like.cfg, logging.New("fatal"))
		if err != nil {
			t.Fatal(err)
		}
		if len(srv.refill.wakes) != 2 {
			t.Errorf("Expected to wake both listeners, got %d", len(srv.refill.wakes))
		}
		wakes := 0
		srv.refill.wakes = []func(){func() { wakes++ }}
		if err := srv.store.CreateRunner(&store.Runner{ID: "r1", Name: "r1", PoolID: srv.cfg.Pools[0].Name, State: "pending"}); err != nil {
			t.Fatal(err)
		}
		if err := srv.runnerMgr.(*runner.Manager).Delete(t.Context(), "r1"); err != nil {
			t.Fatal(err)
		}
		if (wakes == 1) != on {
			t.Errorf("Expected one call only with the setting, got %d with %v", wakes, on)
		}
		if err := srv.store.Close(); err != nil {
			t.Error(err)
		}
	}
}

func TestRefill_Order(t *testing.T) {
	first := map[int]bool{}
	for range 100 { // Always the same one would be a chance of 1 to 2^99
		calls := 0
		r := &refill{}
		for i := range 2 {
			r.wakes = append(r.wakes, func() {
				if calls++; calls == 1 {
					first[i] = true
				}
			})
		}
		r.on.Store(true)
		r.freed()
		if calls != 2 {
			t.Fatalf("Expected to wake both, got %d calls", calls)
		}
	}
	if len(first) != 2 {
		t.Errorf("Expected each of them to be the first one at times, got %v", first)
	}
}
