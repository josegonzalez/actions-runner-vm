package api

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func addUsedJob(t *testing.T, s *store.Store, repository, pool string, d time.Duration) {
	t.Helper()
	end := time.Now().Add(-time.Hour)
	j := &store.Job{GitHubJobID: 1, PoolID: pool, Repository: sql.NullString{String: repository, Valid: true}, QueuedAt: end}
	if err := s.CreateJob(j); err != nil {
		t.Fatal(err)
	}
	j.Status, j.Result = "completed", sql.NullString{String: "succeeded", Valid: true}
	j.StartedAt, j.CompletedAt = sql.NullTime{Time: end.Add(-d), Valid: true}, sql.NullTime{Time: end, Valid: true}
	if err := s.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
}

func TestGetUsage(t *testing.T) {
	srv, s := setupTestServer(t)
	defer func() { _ = s.Close() }()
	addUsedJob(t, s, "o/r", "test-pool", 90*time.Second)
	addUsedJob(t, s, "o/other", "other", time.Second)

	w := visit(srv, http.MethodGet, "/api/v1/usage?since=30d&pool=test-pool", "", "")
	want := `"usage":[{"repository":"o/r","pool":"test-pool","jobs":1,"unknown":0,"minutes":1.5,"billed_minutes":2}]}`
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, want) || !strings.Contains(body, `"covered_since":"`) {
		t.Errorf("Expected %s, got %d %s", want, w.Code, body)
	}
	if w := visit(srv, http.MethodGet, "/api/v1/usage", "", ""); !strings.Contains(w.Body.String(), "o/other") {
		t.Errorf("Expected all pools, got %s", w.Body)
	}
	for _, since := range []string{"-1h", "abc"} {
		if w := visit(srv, http.MethodGet, "/api/v1/usage?since="+since, "", ""); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid since") {
			t.Errorf("Expected 400 for %s, got %d %s", since, w.Code, w.Body)
		}
	}
	if w := visit(srv, http.MethodGet, "/api/v1/usage?pool=unknown", "", ""); !strings.Contains(w.Body.String(), `"usage":[]`) {
		t.Errorf("Expected an empty list, got %s", w.Body)
	}
}

func TestDashboardUsage(t *testing.T) {
	srv, s := setupDashboard(t, "none")
	const note = "Free minutes and public repositories"
	check := func(path string, want, unwanted []string) {
		t.Helper()
		w := visit(srv, http.MethodGet, path, "", "")
		checkBody(t, w, want...)
		checkNoBody(t, w, unwanted...)
	}
	check("/usage", []string{"There are no jobs.", "arvm has no older ones", "Usage</a>"}, []string{note})

	long := "o/" + strings.Repeat("a", 100)
	addUsedJob(t, s, long, "test-pool", 90*time.Second)
	addUsedJob(t, s, "o/<b>", "gone", time.Second)
	addUsedJob(t, s, "", "gone", time.Second)
	check("/usage",
		[]string{`title="` + long + `"`, "text-truncate", "o/&lt;b&gt;", "not known", ">1.50<", ">1.53<", `active" href="/usage?since=30d"`}, []string{"o/<b>", "Cost", note})

	if err := s.SetSetting("job_history_since", "2020-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	srv.poolMgr.Reload([]config.PoolConfig{{Name: "test-pool", PricePerMinute: new(0.006)}})
	check("/usage?since=7d",
		[]string{"Cost</th>", ">0.0120<", note, `active" href="/usage?since=7d"`}, []string{"arvm has no older ones"})
	if w := visit(srv, http.MethodGet, "/usage?since=bad", "", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `active" href="/usage?since=30d"`) {
		t.Errorf("Expected the default period, got %d", w.Code)
	}
}
