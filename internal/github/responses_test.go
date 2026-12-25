package github

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
)

// groupsAPI has one session for each scale set, whose IDs start at 1.
type groupsAPI struct {
	*fakeAPI
	groupSessions map[int]*fakeSession
}

func (f groupsAPI) OpenSession(ctx context.Context, id int, owner string) (session, error) {
	s, ok := f.groupSessions[id]
	if !ok {
		return nil, errors.New("GitHub does not answer")
	}
	return s, nil
}

func newFakeSession() *fakeSession {
	return &fakeSession{messages: make(chan *scaleset.RunnerScaleSetMessage), errs: make(chan error)}
}

// Existing scale sets, so that their IDs do not depend on which is created first.
func startGroups(t *testing.T, sessions map[int]*fakeSession) *Listener {
	t.Helper()
	groups := []pool.Group{testGroup, {Labels: []string{"windows"}, Pools: []string{"b"}}}
	api := &fakeAPI{}
	for i, g := range groups {
		api.sets = append(api.sets, scaleset.RunnerScaleSet{ID: i + 1, Name: scaleSetName("arvm", g), RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true}})
	}
	l := newListener(groupsAPI{api, sessions}, "arvm", groups, &fakeDispatcher{}, &fakeJobs{}, logging.New("fatal"))
	if _, ok := l.LastResponse(); !ok {
		t.Error("Expected GitHub pools before the start")
	}
	if err := l.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	return l
}

func checkAge(t *testing.T, l *Listener, want time.Duration) {
	t.Helper()
	synctest.Wait()
	last, ok := l.LastResponse()
	if !ok || last.IsZero() {
		t.Fatalf("Expected a last answer, got %v and %t", last, ok)
	}
	if got := time.Since(last); got != want {
		t.Errorf("Expected the last answer %s ago, got %s", want, got)
	}
}

func TestLastResponse_NoGroups(t *testing.T) {
	l := newListener(&fakeAPI{}, "arvm", nil, nil, nil, logging.New("fatal"))
	if last, ok := l.LastResponse(); ok || !last.IsZero() {
		t.Errorf("Expected nothing to wait for, got %v and %t", last, ok)
	}
}

func TestLastResponse_OnlyOneSessionOpens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := startGroups(t, map[int]*fakeSession{1: newFakeSession()})
		defer l.Stop()
		if last, ok := l.LastResponse(); !ok || !last.IsZero() {
			t.Errorf("Expected no time before both answered, got %v and %t", last, ok)
		}
	})
}

func TestLastResponse_Messages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := newFakeSession(), newFakeSession()
		l := startGroups(t, map[int]*fakeSession{1: first, 2: second})
		defer l.Stop()
		checkAge(t, l, 0) // The new sessions

		// Empty answers
		for range 10 {
			time.Sleep(time.Minute)
			first.messages <- nil
			second.messages <- nil
			checkAge(t, l, 0)
		}

		// Only the oldest of the last answers counts
		time.Sleep(time.Minute)
		first.messages <- &scaleset.RunnerScaleSetMessage{MessageID: 1}
		checkAge(t, l, time.Minute)
		time.Sleep(3 * time.Minute)
		checkAge(t, l, 4*time.Minute)
		second.messages <- nil
		checkAge(t, l, 3*time.Minute)
	})
}

// After an error, only a new session counts, however long arvm waits for it.
func TestLastResponse_Errors(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		wait time.Duration
	}{
		{"connection lost", errors.New("connection lost"), 5 * time.Second},
		{"rate limit", &scaleset.RateLimitError{Kind: scaleset.RateLimitPrimary, RetryAfter: 30 * time.Minute}, 30 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first, second := newFakeSession(), newFakeSession()
				l := startGroups(t, map[int]*fakeSession{1: first, 2: second})
				defer l.Stop()
				time.Sleep(time.Minute)
				second.messages <- nil
				first.errs <- tt.err
				checkAge(t, l, time.Minute)
				time.Sleep(tt.wait - time.Second)
				second.messages <- nil
				checkAge(t, l, time.Minute+tt.wait-time.Second)
				time.Sleep(time.Second)
				checkAge(t, l, time.Second) // The new session of the first
			})
		})
	}
}
