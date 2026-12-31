package dashboard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
)

func TestConfigCheck_OneAtATime(t *testing.T) {
	d, err := New(Deps{PoolMgr: pool.NewManager(nil, nil, logging.New("error")), TLS: func() bool { return false }, Mode: func() string { return "none" }, Disconnected: func() []string { return nil }, CheckHost: func(*http.Request) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	if d.checks.wait != 10*time.Second {
		t.Errorf("Expected checks to wait 10 seconds, got %s", d.checks.wait)
	}

	synctest.Test(t, func(t *testing.T) {
		d.checks = newConfigChecks()
		d.checks.wait = 100 * time.Millisecond
		started, finish := make(chan struct{}, 2), make(chan struct{})
		d.checks.check = func([]byte, string) error {
			started <- struct{}{}
			<-finish
			return nil
		}
		visit := func(method string, handler http.HandlerFunc) *httptest.ResponseRecorder {
			form := url.Values{"format": {"toml"}, "config": {"a = 1"}}.Encode()
			r := httptest.NewRequest(method, "/config", strings.NewReader(form))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			handler(w, r)
			return w
		}

		first := make(chan *httptest.ResponseRecorder)
		go func() { first <- visit(http.MethodPost, d.handleCheckConfig) }()
		<-started

		second := make(chan *httptest.ResponseRecorder)
		go func() { second <- visit(http.MethodPost, d.handleCheckConfig) }()
		synctest.Wait() // The second check waits now
		if w := visit(http.MethodGet, d.handleConfig); w.Code != http.StatusOK {
			t.Errorf("Expected another page to work during a check, got %d", w.Code)
		}
		select {
		case w := <-second:
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), errBusy.Error()) {
				t.Errorf("Expected the second check to fail, got %d: %s", w.Code, w.Body)
			}
			if !strings.Contains(w.Body.String(), "a = 1") {
				t.Error("Expected the form to keep the configuration")
			}
		case <-started:
			t.Error("Expected one check at a time")
			close(finish)
			<-first
			<-second
			return
		}

		// A check that waits runs once the first one is done
		go func() { second <- visit(http.MethodPost, d.handleCheckConfig) }()
		synctest.Wait()
		close(finish)
		for _, checks := range []chan *httptest.ResponseRecorder{first, second} {
			if w := <-checks; w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Configuration is valid") {
				t.Errorf("Expected the check to succeed, got %d: %s", w.Code, w.Body)
			}
		}
	})
}

// fillChecks starts a check that runs and as many as can wait. It returns
// their results, and a function for each one that ends its request.
func fillChecks(c *configChecks) (results chan error, leave []context.CancelFunc) {
	results = make(chan error, 1+maxWaitingChecks)
	for range 1 + maxWaitingChecks {
		ctx, cancel := context.WithCancel(context.Background())
		leave = append(leave, cancel)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					results <- errors.New("panic")
				}
			}()
			results <- c.run(ctx, nil, "toml")
		}()
		synctest.Wait()
	}
	return results, leave
}

func TestConfigCheck_TooManyWaiting(t *testing.T) {
	d, err := New(Deps{PoolMgr: pool.NewManager(nil, nil, logging.New("error")), TLS: func() bool { return false }, Mode: func() string { return "none" }, Disconnected: func() []string { return nil }, CheckHost: func(*http.Request) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		d.checks = newConfigChecks()
		finish := make(chan struct{})
		d.checks.check = func([]byte, string) error { <-finish; return nil }
		visit := func() (*httptest.ResponseRecorder, time.Duration) {
			form := url.Values{"format": {"toml"}, "config": {"a = 1"}}.Encode()
			r := httptest.NewRequest(http.MethodPost, "/config", strings.NewReader(form))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			start := time.Now()
			d.handleCheckConfig(w, r)
			return w, time.Since(start)
		}

		results, leave := fillChecks(d.checks)
		if len(leave) != 5 || len(results) != 0 {
			t.Errorf("Expected 1 check to run and 4 to wait, got %d with %d results", len(leave), len(results))
		}
		w, waited := visit()
		if w.Code != http.StatusServiceUnavailable || waited != 0 {
			t.Errorf("Expected 503 at once, got %d after %s", w.Code, waited)
		}
		for _, text := range []string{errBusy.Error(), "a = 1"} {
			if !strings.Contains(w.Body.String(), text) {
				t.Errorf("Expected the page to contain %q, got %s", text, w.Body)
			}
		}

		// A user who leaves makes room for another check
		left := time.Now()
		leave[2]()
		if err := <-results; !errors.Is(err, errBusy) || time.Since(left) != 0 {
			t.Errorf("Expected the check to stop waiting at once, got %v after %s", err, time.Since(left))
		}
		synctest.Wait()
		if w, waited := visit(); w.Code != http.StatusServiceUnavailable || waited != maxCheckWait {
			t.Errorf("Expected 503 after %s, got %d after %s", maxCheckWait, w.Code, waited)
		}

		close(finish)
		for range maxWaitingChecks {
			if err := <-results; err != nil && !errors.Is(err, errBusy) {
				t.Error(err)
			}
		}
		for _, cancel := range leave {
			cancel()
		}
	})
}

func TestConfigCheck_Panic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newConfigChecks()
		// Every check of the first round panics, so the second one only fits if
		// they all made room
		for round := range 2 {
			finish := make(chan struct{})
			c.check = func([]byte, string) error { <-finish; panic("check") }
			results, leave := fillChecks(c)
			if len(results) != 0 {
				t.Errorf("Round %d: expected all checks to run or wait, got %d results", round, len(results))
			}
			close(finish)
			for range 1 + maxWaitingChecks {
				if err := <-results; err == nil || err.Error() != "panic" {
					t.Errorf("Round %d: expected every check to run, got %v", round, err)
				}
			}
			for _, cancel := range leave {
				cancel()
			}
		}
	})
}
