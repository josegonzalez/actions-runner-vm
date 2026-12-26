package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func wantPaused(t *testing.T, srv *Server, want bool) {
	t.Helper()
	if _, paused := srv.poolMgr.Paused(); paused != want {
		t.Errorf("Expected paused=%v, got %v", want, paused)
	}
}

func getPause(t *testing.T, srv *Server, token string) map[string]any {
	t.Helper()
	w := send(srv, http.MethodGet, "/api/v1/pause", token, "")
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || err != nil {
		t.Fatalf("Expected the pause, got %d %s", w.Code, w.Body)
	}
	return got
}

func TestPause(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	if got := getPause(t, srv, ""); len(got) != 2 || got["paused"] != false || got["waiting_jobs"] != 0.0 {
		t.Errorf("Expected no pause, got %v", got)
	}

	if w := send(srv, http.MethodPost, "/api/v1/pause", "", ""); w.Code != http.StatusNoContent {
		t.Fatalf("Expected 204, got %d: %s", w.Code, w.Body)
	}
	if err := srv.dispatcher.Converge(context.Background(), srv.poolMgr.Groups()[0], dispatcher.Demand{Assigned: 2}, nil); err != nil {
		t.Fatal(err)
	}
	got := getPause(t, srv, "")
	since, err := time.Parse("2006-01-02T15:04:05Z", got["since"].(string))
	if got["paused"] != true || got["waiting_jobs"] != 2.0 || err != nil || time.Since(since) > time.Minute {
		t.Errorf("Expected a pause with 2 waiting jobs, got %v, %v", got, err)
	}

	series := scrape(t, srv, "")
	if series["arvm_paused"] != 1 || series[`arvm_pool_enabled{pool="test-pool"}`] != 1 {
		t.Errorf("Expected a pause and an enabled pool, got %v", series)
	}
	if w := send(srv, http.MethodGet, "/health", "", ""); w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d", w.Code)
	}

	if w := send(srv, http.MethodPost, "/api/v1/resume", "", ""); w.Code != http.StatusNoContent {
		t.Fatalf("Expected 204, got %d: %s", w.Code, w.Body)
	}
	wantPaused(t, srv, false)
	if got := scrape(t, srv, "")["arvm_paused"]; got != 0 {
		t.Errorf("Expected arvm_paused 0, got %v", got)
	}
}

func TestPause_Scopes(t *testing.T) {
	srv, s := setupTestServerWith(t, func(c *config.APIConfig) { c.Auth.Mode = "required" })
	defer s.Close()
	_, read := createToken(t, s, store.ScopeRead)
	getPause(t, srv, read)
	checkError(t, send(srv, http.MethodPost, "/api/v1/pause", read, ""), http.StatusForbidden)
	wantPaused(t, srv, false)
	if err := srv.poolMgr.Pause(); err != nil {
		t.Fatal(err)
	}
	checkError(t, send(srv, http.MethodPost, "/api/v1/resume", read, ""), http.StatusForbidden)
	wantPaused(t, srv, true)
}

func TestPause_NotSaved(t *testing.T) {
	srv, s := setupTestServer(t)
	s.Close()
	checkError(t, send(srv, http.MethodPost, "/api/v1/pause", "", ""), http.StatusInternalServerError)
	wantPaused(t, srv, false)
}

// The answer does not wait for the runners.
func TestPause_DeletionBlocks(t *testing.T) {
	srv, s, b := setupLogs(t)
	if _, err := s.DB().Exec("UPDATE runners SET state = 'provisioning', github_runner_id = NULL"); err != nil {
		t.Fatal(err)
	}
	if err := srv.runnerMgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	release := blockDeletion(srv, b, time.Minute)
	defer srv.runnerMgr.Stop()
	defer release()
	start := time.Now()
	if w := send(srv, http.MethodPost, "/api/v1/pause", "", ""); w.Code != http.StatusNoContent || time.Since(start) > 20*time.Second {
		t.Errorf("Expected 204 without waiting, got %d after %s", w.Code, time.Since(start))
	}
}

func TestUnknownPool(t *testing.T) {
	srv, s := setupTestServer(t)
	defer s.Close()
	for _, change := range []string{"enable", "disable"} {
		checkError(t, send(srv, http.MethodPost, "/api/v1/pools/typo/"+change, "", ""), http.StatusNotFound)
	}
	if state, err := s.GetPoolState("typo"); state != nil || err != nil {
		t.Errorf("Expected nothing to be saved, got %+v, %v", state, err)
	}
}

func TestDashboard_Pause(t *testing.T) {
	srv, s := setupDashboard(t, "required")
	_, read := createToken(t, s, store.ScopeRead)
	_, write := createToken(t, s, store.ScopeWrite)

	for path, before := range map[string]bool{"/pause": false, "/resume": true} {
		if before {
			if err := srv.poolMgr.Pause(); err != nil {
				t.Fatal(err)
			}
		}
		checkStatus(t, visit(srv, http.MethodPost, path, read, ""), http.StatusForbidden, "")
		checkStatus(t, visit(srv, http.MethodPost, path, write, "", withHeader("Sec-Fetch-Site", "cross-site")), http.StatusForbidden, "")
		wantPaused(t, srv, before)
		if err := srv.poolMgr.Resume(); err != nil {
			t.Fatal(err)
		}
	}

	checkBody(t, visit(srv, http.MethodGet, "/", write, ""), `action="/pause"`, "Pause arvm")
	checkNoBody(t, visit(srv, http.MethodGet, "/", read, ""), `action="/pause"`)
	checkStatus(t, visit(srv, http.MethodPost, "/pause", write, ""), http.StatusSeeOther, "/")
	since, paused := srv.poolMgr.Paused()
	if !paused {
		t.Fatal("Expected a pause")
	}
	banner := "arvm is paused since"
	for _, path := range []string{"/", "/pools", "/jobs", "/runners", "/config"} {
		checkBody(t, visit(srv, http.MethodGet, path, read, ""), banner, since.Format(time.RFC3339))
	}
	checkBody(t, visit(srv, http.MethodGet, "/", write, ""), `action="/resume"`, "Resume arvm")
	// Everyone can see this page
	checkNoBody(t, visit(srv, http.MethodGet, "/signin", "", ""), banner)

	for _, mode := range []string{"none", "optional"} {
		open, _ := setupDashboard(t, mode)
		if err := open.poolMgr.Pause(); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/", "/signin"} {
			refused := visit(open, http.MethodGet, path, "", "", func(r *http.Request) { r.Host = "runner-host" })
			checkNoBody(t, refused, banner)
		}
		checkBody(t, visit(open, http.MethodGet, "/", "", "", func(r *http.Request) { r.Host = "localhost" }), banner)
	}

	checkStatus(t, visit(srv, http.MethodPost, "/resume", write, ""), http.StatusSeeOther, "/")
	for _, path := range []string{"/", "/pools", "/jobs"} {
		w := visit(srv, http.MethodGet, path, read, "")
		checkNoBody(t, w, banner)
		// The tables' refresh replaces the banner
		if n := strings.Count(w.Body.String(), `id="pause-banner"`); n != 1 {
			t.Errorf("Expected a place for the banner on %s, got %d", path, n)
		}
	}
}
