package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
)

func existingSet(disableUpdate bool) scaleset.RunnerScaleSet {
	return scaleset.RunnerScaleSet{
		ID: 9, Name: scaleSetName("arvm", testGroup), RunnerGroupID: 1, RunnerGroupName: "Default",
		Labels:        []scaleset.Label{{Type: "system", Name: "Linux"}, {Type: "", Name: "self-hosted"}},
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: disableUpdate},
		CreatedOn:     time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
		Statistics:    &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 3},
	}
}

func TestListenerDisablesUpdates(t *testing.T) {
	accepted := func(set scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) { return &set, nil }
	ignored := func(set scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
		set.RunnerSetting.DisableUpdate = false
		return &set, nil
	}
	refused := func(scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) { return nil, errors.New("refused") }
	empty := func(scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) { return nil, nil }

	for _, tt := range []struct {
		name                       string
		sets                       []scaleset.RunnerScaleSet
		update                     func(scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
		creates, updates, warnings int
	}{
		{"new", nil, accepted, 1, 0, 0},
		{"accepted", []scaleset.RunnerScaleSet{existingSet(false)}, accepted, 0, 1, 0},
		{"already set", []scaleset.RunnerScaleSet{existingSet(true)}, accepted, 0, 0, 0},
		{"ignored", []scaleset.RunnerScaleSet{existingSet(false)}, ignored, 0, 1, 1},
		{"refused", []scaleset.RunnerScaleSet{existingSet(false)}, refused, 0, 1, 1},
		{"no answer", []scaleset.RunnerScaleSet{existingSet(false)}, empty, 0, 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeAPI{
				sets: tt.sets, update: tt.update,
				session: &fakeSession{messages: make(chan *scaleset.RunnerScaleSetMessage), errs: make(chan error)},
			}
			logs := &syncBuffer{}
			l := newListener(api, "arvm", []pool.Group{testGroup}, &fakeDispatcher{}, &fakeJobs{}, logging.NewWithOutput("warn", logs))
			l.minBackoff = time.Millisecond
			if err := l.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(l.Stop)
			sessions := func(n int) func() bool {
				return func() bool {
					api.mu.Lock()
					defer api.mu.Unlock()
					return api.sessions == n
				}
			}
			eventually(t, "a session", sessions(1))
			api.session.errs <- errors.New("connection lost")
			eventually(t, "a new session", sessions(2))
			l.Stop()

			if api.creates != tt.creates || len(api.updates) != tt.updates {
				t.Errorf("Expected %d created and %d updated, got %d and %d", tt.creates, tt.updates, api.creates, len(api.updates))
			}
			if got := strings.Count(logs.String(), "Failed to turn off the updates"); got != tt.warnings {
				t.Errorf("Expected %d warnings, got %s", tt.warnings, logs)
			}
			if tt.creates > 0 && !api.sets[0].RunnerSetting.DisableUpdate {
				t.Error("Expected a new scale set without updates")
			}
			want := existingSet(true)
			want.Statistics = nil
			for _, got := range api.updates {
				if !reflect.DeepEqual(got, want) {
					t.Errorf("Expected %+v, got %+v", want, got)
				}
			}
		})
	}
}

func TestDisableUpdates_RateLimit(t *testing.T) {
	api := &fakeAPI{sets: []scaleset.RunnerScaleSet{existingSet(false)}, update: func(set scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) { return &set, nil }}
	l := newListener(api, "arvm", nil, nil, nil, logging.New("error"))
	clock := &testClock{}
	l.newRunners.now = clock.now
	_ = l.newRunners.do(func() error { return &scaleset.RateLimitError{RetryAfter: 10 * time.Minute} })

	for _, want := range []int{0, 1} {
		if set, err := l.ensureScaleSet(context.Background(), testGroup); err != nil || set.ID != 9 {
			t.Fatalf("Expected scale set 9, got %+v and %v", set, err)
		}
		if len(api.updates) != want {
			t.Errorf("Expected %d updates, got %d", want, len(api.updates))
		}
		clock.skip(11 * time.Minute)
	}
}

// The real client has its own retries and encoding.
func TestDisableUpdates_Request(t *testing.T) {
	const path = "/tenant/_apis/runtime/runnerscalesets"
	set := `{"id":9,"name":"arvm-x","runnerGroupId":1,"runnerGroupName":"Default","labels":[{"type":"system","name":"Linux"}],` +
		`"runnerSetting":{"disableUpdate":%t},"createdOn":"2026-05-01T00:00:00Z","statistics":{"totalAssignedJobs":3}}`
	for _, tt := range []struct {
		name     string
		got      answer
		warnings int
	}{
		{"accepted", answer{status: 200, body: fmt.Sprintf(set, true)}, 0},
		{"ignored", answer{status: 200, body: fmt.Sprintf(set, false)}, 1},
		{"refused", answer{status: 400, body: `{}`}, 1},
		{"long rate limit", rateLimited(http.StatusTooManyRequests, tooLong), 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var bodies []map[string]any
			mux := newScaleSetMux()
			mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
				answer{status: 200, body: `{"count":1,"value":[` + fmt.Sprintf(set, false) + `]}`}.write(w)
			})
			mux.HandleFunc("PATCH "+path+"/9", func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				bodies = append(bodies, body)
				tt.got.write(w)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			logs := &syncBuffer{}
			log := logging.NewWithOutput("warn", logs)
			c, err := NewClient(testConfig(t, srv.URL), metrics.New(), log)
			if err != nil {
				t.Fatal(err)
			}
			l := NewListener(c, "arvm", nil, nil, nil, log)
			for range 2 {
				if _, err := l.ensureScaleSet(context.Background(), testGroup); err != nil {
					t.Fatal(err)
				}
			}

			want := []map[string]any{{
				"id": 9.0, "name": "arvm-x", "runnerGroupId": 1.0, "runnerGroupName": "Default",
				"labels":        []any{map[string]any{"type": "system", "name": "Linux"}},
				"RunnerSetting": map[string]any{"disableUpdate": true}, "createdOn": "2026-05-01T00:00:00Z",
			}}
			if !reflect.DeepEqual(bodies, want) {
				t.Errorf("Expected %v, got %v", want, bodies)
			}
			if got := strings.Count(logs.String(), "\n"); got != tt.warnings {
				t.Errorf("Expected %d warnings, got %s", tt.warnings, logs)
			}
		})
	}
}

// slowUpdateAPI never answers the change of a scale set.
type slowUpdateAPI struct{ *fakeAPI }

func (slowUpdateAPI) UpdateRunnerScaleSet(ctx context.Context, _ int, _ *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestDisableUpdates_NoAnswer(t *testing.T) {
	for _, tt := range []struct {
		name     string
		stop     time.Duration // 0 if arvm keeps running
		want     time.Duration
		warnings int
	}{
		{"goes on", 0, scaleSetUpdateTimeout, 1},
		{"arvm stops", time.Second, time.Second, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := &syncBuffer{}
				api := slowUpdateAPI{&fakeAPI{sets: []scaleset.RunnerScaleSet{existingSet(false)}}}
				l := newListener(api, "arvm", nil, nil, nil, logging.NewWithOutput("warn", logs))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.stop > 0 {
					time.AfterFunc(tt.stop, cancel)
				}
				started := time.Now()
				if _, err := l.ensureScaleSet(ctx, testGroup); err != nil {
					t.Fatal(err)
				}
				if got := time.Since(started); got != tt.want {
					t.Errorf("Expected a wait of %s, got %s", tt.want, got)
				}
				if got := strings.Count(logs.String(), "\n"); got != tt.warnings {
					t.Errorf("Expected %d warnings, got %s", tt.warnings, logs)
				}
			})
		})
	}
}

func TestDisableUpdates_TwoGroups(t *testing.T) {
	groups := []pool.Group{testGroup, {Labels: []string{"arm64"}, Pools: []string{"b"}}}
	api := &fakeAPI{
		// The scale sets still have the old setting at the next connection
		update:  func(set scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) { return &set, nil },
		session: &fakeSession{messages: make(chan *scaleset.RunnerScaleSetMessage), errs: make(chan error)},
	}
	for i, g := range groups {
		set := existingSet(false)
		set.ID, set.Name = i+1, scaleSetName("arvm", g)
		api.sets = append(api.sets, set)
	}
	l := newListener(api, "arvm", groups, &fakeDispatcher{}, &fakeJobs{}, logging.New("fatal"))
	l.minBackoff, l.maxBackoff = time.Millisecond, time.Millisecond
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Stop)

	opened := func(id int) int {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.openedBy[id]
	}
	eventually(t, "several connections of each group", func() bool {
		select {
		case api.session.errs <- errors.New("connection lost"): // Of any group
		default:
		}
		return opened(1) >= 3 && opened(2) >= 3
	})
	l.Stop()

	changes := map[string]int{}
	for _, set := range api.updates {
		changes[set.Name]++
	}
	if want := map[string]int{api.sets[0].Name: 1, api.sets[1].Name: 1}; !reflect.DeepEqual(changes, want) {
		t.Errorf("Expected %v, got %v", want, changes)
	}
}
