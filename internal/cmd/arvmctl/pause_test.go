package arvmctl

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/pkg/client"
	"github.com/spf13/cobra"
)

// answers is a server whose lists of runners are sent one after the other. The last
// one is repeated.
type answers struct {
	mu       sync.Mutex
	runners  [][]client.Runner
	pools    []client.Pool
	waiting  int
	resumes  int // The number of the request for the pause that is told that there is none
	pauses   int
	requests []string
	onList   func()
	fail     func(request int, w http.ResponseWriter) bool // Answers a request itself
}

func (a *answers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = append(a.requests, r.Method+" "+r.URL.Path)
	if a.fail != nil && a.fail(len(a.requests), w) {
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/pause":
		a.pauses++
		_ = json.NewEncoder(w).Encode(client.PauseStatus{Paused: a.pauses != a.resumes, WaitingJobs: a.waiting})
	case "GET /api/v1/runners":
		if a.onList != nil {
			a.onList()
		}
		_ = json.NewEncoder(w).Encode(a.runners[0])
		if len(a.runners) > 1 {
			a.runners = a.runners[1:]
		}
	case "GET /api/v1/pools":
		_ = json.NewEncoder(w).Encode(a.pools)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (a *answers) wait(t *testing.T, ctx context.Context, stuckAfter time.Duration) (string, error) {
	t.Helper()
	server := httptest.NewServer(a)
	defer server.Close()
	var out bytes.Buffer
	err := drainWait{client: client.New(server.URL, ""), out: &out, interval: time.Millisecond, stuckAfter: stuckAfter, giveUpAfter: 100 * time.Millisecond}.run(ctx)
	return out.String(), err
}

const end = "No runner has to be waited for\n"

func TestPauseWait(t *testing.T) {
	busy := client.Runner{Name: "r1", State: "busy", InstanceID: "i"}
	failed := client.Runner{Name: "r2", State: "failed"}
	terminating := client.Runner{Name: "r3", State: "terminating", InstanceID: "i", BackendType: "down"}
	broken := client.Runner{Name: "r4", State: "failed", InstanceID: "i"}
	idle := client.Runner{Name: "r5\n\x1b[2Jr6", State: "idle", InstanceID: "i", BackendType: "down"}
	gitea := client.Runner{Name: "r7", State: "registering", Provider: "gitea"}
	none := []client.Runner{}
	for name, tt := range map[string]struct {
		a     *answers
		stuck time.Duration
		want  string
	}{
		"busy twice":  {&answers{runners: [][]client.Runner{{busy}, {busy}, none}}, time.Hour, "1 runner left\n" + end},
		"two":         {&answers{runners: [][]client.Runner{{busy, terminating}, {busy}, none}}, time.Hour, "2 runners left\n1 runner left\n" + end},
		"failed":      {&answers{runners: [][]client.Runner{{failed}}}, time.Hour, end + "1 failed runner is kept\n"},
		"kept":        {&answers{runners: [][]client.Runner{{{Name: "r8", State: "kept", InstanceID: "i"}}}}, time.Hour, end + "1 failed runner is kept\n"},
		"terminating": {&answers{runners: [][]client.Runner{{terminating, busy}, {terminating, busy}, {terminating, busy}, none}}, 0, "2 runners left\n  r3 is terminating\n" + end},
		"unavailable": {
			&answers{runners: [][]client.Runner{{terminating}, {terminating}, none}, pools: []client.Pool{{Backend: "down", Available: new(false)}}}, 0,
			"1 runner left\n  r3 is terminating. Its instance cannot be deleted until the backend down works again\n" + end,
		},
		"failed with an instance": {&answers{runners: [][]client.Runner{{broken}, {broken}, {failed}}}, 0, "1 runner left\n  r4 is failed\n" + end + "1 failed runner is kept\n"},
		"not confirmed": {
			&answers{runners: [][]client.Runner{{idle, gitea}, {idle, gitea}, none}, pools: []client.Pool{{Backend: "down", Available: new(false)}}}, 0,
			"2 runners left\n  r5??[2Jr6 is idle. GitHub has not confirmed that it has no job, see the log of arvm\n" +
				"  r7 is registering. Gitea has not confirmed that it has no job, see the log of arvm\n" + end,
		},
		"waiting jobs": {&answers{runners: [][]client.Runner{none}, waiting: 2}, time.Hour, end + "2 jobs wait until arvm resumes\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if out, err := tt.a.wait(t, t.Context(), tt.stuck); err != nil || out != tt.want {
				t.Errorf("Expected %q, got %q, %v", tt.want, out, err)
			}
		})
	}

	a := &answers{runners: [][]client.Runner{{busy}}, resumes: 2}
	if _, err := a.wait(t, t.Context(), time.Hour); err == nil || !strings.Contains(err.Error(), "resumed") {
		t.Errorf("Expected an error after arvm was resumed, got %v", err)
	}
}

func TestPauseWait_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := &answers{runners: [][]client.Runner{{{Name: "r1", State: "busy"}}}, onList: cancel}
	if _, err := a.wait(t, ctx, time.Hour); err == nil {
		t.Error("Expected an error")
	}
	if slices.Contains(a.requests, "POST /api/v1/resume") {
		t.Errorf("Expected the pause to stay, got %v", a.requests)
	}
}

func TestPauseWait_FailedRequests(t *testing.T) {
	status := func(code int) func(http.ResponseWriter) { return func(w http.ResponseWriter) { w.WriteHeader(code) } }
	null := func(w http.ResponseWriter) { _, _ = w.Write([]byte("null")) }
	hangUp := func(http.ResponseWriter) { panic(http.ErrAbortHandler) }
	for name, tt := range map[string]struct {
		answer     func(http.ResponseWriter)
		from, to   int // Requests that fail. Those with even numbers are for the runners
		wantErr    string
		wantAtOnce bool
	}{
		"away for a moment": {hangUp, 1, 4, "", false},
		"restarting proxy":  {status(http.StatusBadGateway), 2, 4, "", false},
		"too many requests": {status(http.StatusTooManyRequests), 1, 2, "", false},
		"no list once":      {null, 2, 3, "", false},
		"stays away":        {hangUp, 1, 1 << 30, "This did not end the pause, and you can run the command again", false},
		"not allowed":       {status(http.StatusForbidden), 1, 1 << 30, "403 Forbidden. This did not end the pause", true},
		"token not valid":   {status(http.StatusUnauthorized), 2, 1 << 30, "401 Unauthorized", true},
	} {
		t.Run(name, func(t *testing.T) {
			a := &answers{runners: [][]client.Runner{{}}}
			a.fail = func(request int, w http.ResponseWriter) bool {
				if request < tt.from || request >= tt.to {
					return false
				}
				tt.answer(w)
				return true
			}
			out, err := a.wait(t, t.Context(), time.Hour)
			if tt.wantErr == "" {
				if err != nil || out != end {
					t.Errorf("Expected the end, got %q, %v", out, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || strings.Contains(out, end) {
				t.Errorf("Expected the error %q, got %q, %v", tt.wantErr, out, err)
			}
			if (len(a.requests) == tt.from) != tt.wantAtOnce {
				t.Errorf("Expected the end at once: %t, got %d requests", tt.wantAtOnce, len(a.requests))
			}
		})
	}

	// Each outage has the whole time
	a := &answers{runners: [][]client.Runner{{{Name: "r1", State: "busy"}}}}
	start, again := time.Now(), false
	a.fail = func(request int, w http.ResponseWriter) bool {
		if request == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		if again || time.Since(start) < 200*time.Millisecond {
			return false
		}
		again, a.runners = true, [][]client.Runner{{}}
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	if out, err := a.wait(t, t.Context(), time.Hour); err != nil || out != "1 runner left\n"+end {
		t.Errorf("Expected the end after two short outages, got %q, %v", out, err)
	}

	// A null list is never taken for an empty one
	a = &answers{runners: [][]client.Runner{nil}}
	if out, err := a.wait(t, t.Context(), time.Hour); err == nil || strings.Contains(out, end) {
		t.Errorf("Expected an error, got %q, %v", out, err)
	}
}

// main exits with code 1 for each error. The signal must not end the test itself.
func TestPauseCommand_Interrupted(t *testing.T) {
	a := &answers{runners: [][]client.Runner{{{Name: "r1", State: "busy"}}}}
	a.onList = func() { _ = syscall.Kill(syscall.Getpid(), syscall.SIGINT) }
	server := httptest.NewServer(a)
	defer server.Close()
	oldURL := serverURL
	serverURL, pauseWait = server.URL, true
	defer func() { serverURL, pauseWait = oldURL, false }()
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&bytes.Buffer{})
	if err := runPause(cmd, nil); err == nil || !strings.Contains(err.Error(), "stopped waiting, but this did not end the pause") {
		t.Errorf("Expected an error, got %v", err)
	}
}

func TestPauseCommands(t *testing.T) {
	a := &answers{runners: [][]client.Runner{{}}}
	server := httptest.NewServer(a)
	defer server.Close()
	oldURL := serverURL
	serverURL = server.URL
	defer func() { serverURL, pauseWait = oldURL, false }()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)

	for _, step := range []struct {
		run  func(*cobra.Command, []string) error
		wait bool
		want string
	}{
		{runPause, false, "arvm is paused\n"},
		{runPause, true, "arvm is paused\n" + end},
		{runResume, false, "arvm is not paused any more\n"},
	} {
		out.Reset()
		pauseWait = step.wait
		if err := step.run(cmd, nil); err != nil || out.String() != step.want {
			t.Errorf("Expected %q, got %q, %v", step.want, out.String(), err)
		}
	}
	want := []string{"POST /api/v1/pause", "POST /api/v1/pause", "GET /api/v1/pause", "GET /api/v1/runners", "POST /api/v1/resume"}
	if !slices.Equal(a.requests, want) {
		t.Errorf("Expected %v, got %v", want, a.requests)
	}

	server.Config.Handler = http.NotFoundHandler()
	if runPause(cmd, nil) == nil || runResume(cmd, nil) == nil {
		t.Error("Expected errors")
	}
}
