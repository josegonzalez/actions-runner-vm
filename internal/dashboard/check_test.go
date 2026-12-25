package dashboard

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestConfigCheck_OneAtATime(t *testing.T) {
	d, err := New(Deps{TLS: func() bool { return false }, Mode: func() string { return "none" }})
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
