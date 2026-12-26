package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/notify"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// problemTest is a server with pools, whose providers and backends a test controls.
type problemTest struct {
	*testing.T
	srv     *Server
	started time.Time
	last    map[string]time.Time
	down    map[string]bool // Backends
}

func testProblems(t *testing.T, f func(pt *problemTest)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s, err := store.New(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		pt := &problemTest{T: t, started: time.Now(), last: map[string]time.Time{}, down: map[string]bool{}}
		m := pool.NewManager([]config.PoolConfig{
			{Name: "b", Backend: "pi1", MaxRunners: 1},
			{Name: "a", Backend: "pi1", MaxRunners: 1, Provider: config.ProviderGitea},
			{Name: "c", Backend: "pi2", MaxRunners: 1},
			{Name: "off", Backend: "pi3", MaxRunners: 1, Enabled: new(false)},
		}, s, logging.New("fatal"))
		m.WatchBackends(func(name string) bool { return !pt.down[name] })
		answer := func(provider string) func() (time.Time, bool) {
			return func() (time.Time, bool) { return pt.last[provider], true }
		}
		pt.srv = &Server{poolMgr: m, answers: []answers{
			{config.ProviderGitHub, "GitHub", answer(config.ProviderGitHub), problemAfter},
			{config.ProviderGitea, "Gitea", answer(config.ProviderGitea), problemAfter + time.Minute},
			{"none", "None", func() (time.Time, bool) { return time.Time{}, false }, 0},
		}}
		pt.answered()
		f(pt)
	})
}

func (pt *problemTest) answered() {
	pt.last[config.ProviderGitHub], pt.last[config.ProviderGitea] = time.Now(), time.Now()
}

func (pt *problemTest) state(key string) notify.State {
	pt.Helper()
	for _, s := range pt.srv.problems(pt.started, time.Now()) {
		if s.Key == key {
			return s.State
		}
	}
	pt.Errorf("Expected a state of %s", key)
	return -1
}

func (pt *problemTest) wantState(key string, want notify.State) {
	pt.Helper()
	if got := pt.state(key); got != want {
		pt.Errorf("Expected the state %d of %s, got %d", want, key, got)
	}
}

// wantProblems compares the lines about the problems that there are.
func (pt *problemTest) wantProblems(want ...string) {
	pt.Helper()
	var got []string
	for _, s := range pt.srv.problems(pt.started, time.Now()) {
		if s.State == notify.Fails {
			got = append(got, s.Begins)
		} else if s.Begins != "" || s.Ends == "" {
			pt.Errorf("Unexpected status %+v", s)
		}
	}
	if !slices.Equal(got, want) {
		pt.Errorf("Expected the problems %q, got %q", want, got)
	}
}

func (pt *problemTest) fail(name string, times int) {
	for range times {
		pt.srv.poolMgr.ProvisionFailed(name, "id-"+name)
		time.Sleep(5 * time.Minute) // At least as long as each delay
		pt.answered()
	}
}

func TestProblems_Provider(t *testing.T) {
	testProblems(t, func(pt *problemTest) {
		time.Sleep(problemAfter - time.Second)
		pt.wantProblems()
		time.Sleep(time.Second)
		pt.wantProblems("GitHub has not answered requests for jobs for 10 minutes.")
		pt.wantState("provider gitea", notify.Works)
		time.Sleep(time.Minute)
		pt.wantProblems("GitHub has not answered requests for jobs for 11 minutes.", "Gitea has not answered requests for jobs for 11 minutes.")
		pt.answered()
		pt.wantState("provider github", notify.Works)

		// The time counts from the start, and nothing is known before the first answer
		pt.last, pt.started = map[string]time.Time{}, time.Now()
		time.Sleep(problemAfter - time.Second)
		pt.wantState("provider github", notify.Unknown)
		time.Sleep(time.Second)
		pt.wantState("provider github", notify.Fails)
	})
}

func TestProblems_Backend(t *testing.T) {
	testProblems(t, func(pt *problemTest) {
		pt.down["pi1"], pt.down["pi3"] = true, true
		pt.wantState("backend pi1", notify.Unknown)
		pt.wantState("backend pi2", notify.Works)
		time.Sleep(problemAfter)
		pt.answered()
		pt.wantProblems("Backend pi1: not available for 10 minutes. 2 pools get no runners.")
		if err := pt.srv.poolMgr.Disable("a"); err != nil {
			pt.Fatal(err)
		}
		pt.wantProblems("Backend pi1: not available for 10 minutes. 1 pool gets no runners.")
		if err := pt.srv.poolMgr.Pause(); err != nil {
			pt.Fatal(err)
		}
		pt.wantState("backend pi1", notify.Ignored)
		if err := pt.srv.poolMgr.Resume(); err != nil {
			pt.Fatal(err)
		}
		pt.down["pi1"] = false
		pt.wantState("backend pi1", notify.Works)
	})
}

func TestProblems_Pool(t *testing.T) {
	testProblems(t, func(pt *problemTest) {
		pt.wantState("pool b", notify.Unknown)
		pt.fail("b", 1)
		time.Sleep(5 * time.Minute)
		pt.fail("b", 1)
		pt.wantProblems() // 10 minutes, but only two failures
		pt.fail("b", 1)
		pt.wantProblems("Pool b: runners fail to start (3 times in a row). See: arvmctl runner logs id-b")

		for name, change := range map[string]func() error{
			"disabled": func() error { return pt.srv.poolMgr.Disable("b") }, "paused": pt.srv.poolMgr.Pause,
		} {
			if err := change(); err != nil {
				pt.Fatal(err)
			}
			if got := pt.state("pool b"); got != notify.Ignored {
				pt.Errorf("%s: expected the pool to be ignored, got %d", name, got)
			}
			if err := pt.srv.poolMgr.Enable("b"); err != nil {
				pt.Fatal(err)
			}
			if err := pt.srv.poolMgr.Resume(); err != nil {
				pt.Fatal(err)
			}
			// It does not fail now only because it did before
			pt.wantState("pool b", notify.Unknown)
			pt.fail("b", 2)
			pt.wantState("pool b", notify.Unknown)
			pt.fail("b", 1)
			pt.wantState("pool b", notify.Fails)
		}
		pt.srv.poolMgr.ProvisionSucceeded("b")
		pt.wantState("pool b", notify.Works)

		// Without new attempts, it is not known any more
		pt.fail("b", 3)
		pt.wantState("pool b", notify.Fails)
		last := pt.srv.poolMgr.Attempts("b").Last
		time.Sleep(pool.StaleFailures)
		pt.answered()
		pt.wantProblems()
		statuses := pt.srv.problems(pt.started, time.Now())
		if i := slices.IndexFunc(statuses, func(s notify.Status) bool { return s.Key == "pool b" }); !statuses[i].Quiet.Equal(last) {
			pt.Errorf("Expected the time of the last failure, got %+v", statuses[i])
		}
	})
}

// Failures within a short time are not enough, also long after them.
func TestProblems_ShortPoolFailure(t *testing.T) {
	testProblems(t, func(pt *problemTest) {
		failing := func(d time.Duration) {
			for range 2 {
				pt.srv.poolMgr.ProvisionFailed("b", "id")
				time.Sleep(d / 2)
			}
			pt.srv.poolMgr.ProvisionFailed("b", "id")
			pt.answered()
		}
		failing(problemAfter - time.Second)
		for range 20 {
			pt.wantState("pool b", notify.Unknown)
			time.Sleep(5 * time.Minute)
			pt.answered()
		}
		pt.srv.poolMgr.ProvisionSucceeded("b")
		failing(problemAfter)
		pt.wantState("pool b", notify.Fails)
	})
}

// The delay between attempts stays while a pool is disabled.
func TestProblems_KeepsDelay(t *testing.T) {
	testProblems(t, func(pt *problemTest) {
		pt.srv.poolMgr.ProvisionFailed("b", "id")
		if err := pt.srv.poolMgr.Disable("b"); err != nil {
			pt.Fatal(err)
		}
		pt.wantState("pool b", notify.Ignored)
		if err := pt.srv.poolMgr.Enable("b"); err != nil {
			pt.Fatal(err)
		}
		if !pt.srv.poolMgr.BackingOff("b") {
			pt.Error("Expected the delay to stay")
		}
	})
}

// With a long poll_interval, an outage of Gitea is reported as that, and not as a pool.
func TestProblems_LongPollInterval(t *testing.T) {
	testProblems(t, func(pt *problemTest) {
		const limit = problemAfter + 30*time.Minute
		pt.srv.answers[1].limit = limit
		for passed := time.Duration(0); passed < limit; passed += time.Minute {
			pt.last[config.ProviderGitHub] = time.Now()
			pt.srv.poolMgr.ProvisionFailed("a", "id")
			pt.wantProblems()
			time.Sleep(time.Minute)
		}
		pt.last[config.ProviderGitHub] = time.Now()
		pt.srv.poolMgr.ProvisionFailed("a", "id")
		pt.wantProblems("Gitea has not answered requests for jobs for 40 minutes.")
	})
}

// Runners fail if their provider does not answer, which is only one problem.
func TestProblems_PoolWithoutProvider(t *testing.T) {
	testProblems(t, func(pt *problemTest) {
		for range 3 {
			pt.srv.poolMgr.ProvisionFailed("a", "id")
			pt.srv.poolMgr.ProvisionFailed("b", "id")
			time.Sleep(6 * time.Minute)
			pt.last[config.ProviderGitea] = time.Now()
		}
		pt.wantProblems("GitHub has not answered requests for jobs for 18 minutes.", "Pool a: runners fail to start (3 times in a row). See: arvmctl runner logs id")
		pt.answered()
		pt.wantState("pool b", notify.Unknown)
		pt.fail("b", 2)
		pt.wantState("pool b", notify.Unknown)
		pt.fail("b", 1)
		pt.wantState("pool b", notify.Fails)
	})
}

// The server sends what it finds.
func TestServer_SendsProblems(t *testing.T) {
	bodies := make(chan string, 1)
	receiver := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		bodies <- string(data)
	}))
	defer receiver.Close() // Outside of the bubble, whose time it would stop
	testProblems(t, func(pt *problemTest) {
		s, err := store.New(filepath.Join(pt.TempDir(), "problems.db"))
		if err != nil {
			pt.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		pt.srv.cfg, pt.srv.store, pt.srv.log = &config.Config{}, s, logging.New("fatal")
		pt.srv.cfg.Notifications.WebhookURL = receiver.URL
		stop := startBackground(pt.Context(), pt.srv.watchProblems)
		time.Sleep(problemAfter + time.Second)
		stop()
	})
	select {
	case body := <-bodies:
		if !strings.Contains(body, "GitHub has not answered requests for jobs for 10 minutes.") {
			t.Errorf("Unexpected message %s", body)
		}
	default:
		t.Error("Expected a message")
	}
}

// The server watches for problems while it runs. Without a webhook, it forgets them.
func TestRun_WatchesProblems(t *testing.T) {
	srv := newTestServer(t, "127.0.0.1:0")
	(&recorder{}).use(srv)
	if err := srv.store.SetSetting(store.SettingReportedProblems, "{}"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	deadline := time.Now().Add(20 * time.Second)
	for found := true; found; time.Sleep(time.Millisecond) {
		var err error
		if _, found, err = srv.store.GetSetting(store.SettingReportedProblems); err != nil || time.Now().After(deadline) {
			t.Fatalf("Expected the setting to be deleted, %v", err)
		}
	}
	cancel()
	if err := <-result; err != nil {
		t.Error(err)
	}
}

// The server forgets problems without a webhook.
func TestServer_WatchProblems(t *testing.T) {
	bodies := make(chan string, 1)
	receiver := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		bodies <- string(data)
	}))
	defer receiver.Close()
	for _, address := range []string{receiver.URL + "/XXXX", ""} {
		srv := newTestServer(t, "127.0.0.1:0")
		srv.cfg.Notifications.WebhookURL = address
		stored := `{"backend gone":{"reported":true}}`
		if err := srv.store.SetSetting(store.SettingReportedProblems, stored); err != nil {
			t.Fatal(err)
		}
		stop := startBackground(t.Context(), srv.watchProblems)
		if address == "" {
			deadline := time.Now().Add(20 * time.Second)
			for found := true; found; time.Sleep(time.Millisecond) {
				var err error
				if _, found, err = srv.store.GetSetting(store.SettingReportedProblems); err != nil || time.Now().After(deadline) {
					t.Fatalf("Expected the setting to be deleted, %v", err)
				}
			}
		}
		stop()
		srv.shutdown()
	}

	srv := newTestServer(t, "127.0.0.1:0")
	defer srv.shutdown()
	status := []notify.Status{{Key: "x", State: notify.Fails, Begins: "It fails."}}
	if len(srv.answers) != 1 || srv.answers[0].title != "GitHub" || srv.answers[0].limit != problemAfter {
		t.Errorf("Expected that GitHub is watched, got %+v", srv.answers)
	}
	if err := notify.Send(t.Context(), receiver.URL, notify.Message([]string{status[0].Begins})); err != nil {
		t.Fatal(err)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(<-bodies), &body); err != nil || len(body) != 1 || !strings.HasSuffix(body["text"], ":\n- It fails.") {
		t.Errorf("Unexpected body %v, %v", body, err)
	}
}

func TestReload_Webhook(t *testing.T) {
	rt := startReloads(t, &recorder{})
	var old atomic.Bool
	rt.reload(t, rt.changed(func(cfg *config.Config) {
		cfg.Notifications.WebhookURL = "https://hooks.example.com/XXXX"
		old.Store(true)
	}))
	if text := rt.log.String(); !old.Load() || !strings.Contains(text, "notifications.webhook_url") || strings.Contains(text, "XXXX") || strings.Contains(text, "hooks.example.com") {
		t.Errorf("Expected the name of the setting without its value:\n%s", text)
	}
}

func TestNew_Webhook(t *testing.T) {
	valid := newTestServer(t, "127.0.0.1:0")
	valid.shutdown()
	cfg := *valid.cfg
	cfg.Gitea = config.GiteaConfig{URL: "https://gitea.example.com", Token: "x", Scope: config.ScopeConfig{Type: "instance"}, PollInterval: "2m"}
	pool := cfg.Pools[0]
	pool.Name, pool.Provider = "p-gitea", config.ProviderGitea
	cfg.Pools = append(slices.Clone(cfg.Pools), pool)
	cfg.Notifications.WebhookURL = "http://hooks.example.com/XXXX"
	log := &syncBuffer{}
	srv, err := New(&cfg, logging.NewWithOutput("warn", log))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.shutdown()
	if text := log.String(); !strings.Contains(text, "webhook_url starts with http://") || strings.Contains(text, "XXXX") {
		t.Errorf("Expected a warning without the address, got %s", text)
	}
	if len(srv.answers) != 2 || srv.answers[1].title != "Gitea" || srv.answers[1].limit != problemAfter+2*time.Minute {
		t.Errorf("Expected that both providers are watched, got %+v", srv.answers)
	}
	if _, ok := srv.answers[1].last(); !ok {
		t.Error("Expected that Gitea is asked for jobs")
	}
}
