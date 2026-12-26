package github

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/dispatcher"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

type storedRunners struct {
	s       *store.Store
	created atomic.Int32
}

func (r *storedRunners) CreateRunner(_ context.Context, poolName string, _ types.JITConfigurer) (string, error) {
	r.created.Add(1)
	return "new", r.s.CreateRunner(&store.Runner{ID: "new", Name: "new", PoolID: poolName, State: "pending"})
}

func TestListener_Pause(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	log := logging.New("error")
	poolMgr := pool.NewManager([]config.PoolConfig{{Name: "a", Labels: []string{"linux"}, MaxRunners: 3}}, s, log)
	runners := &storedRunners{s: s}
	session := &fakeSession{messages: make(chan *scaleset.RunnerScaleSetMessage), errs: make(chan error)}
	l := newListener(&fakeAPI{session: session}, "arvm", poolMgr.Groups(), dispatcher.New(10, runners, poolMgr, log), &fakeJobs{}, log)
	l.convergeInterval = time.Hour
	// The initial statistics have an assigned job
	if err := poolMgr.Disable("a"); err != nil {
		t.Fatal(err)
	}
	if err := l.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { l.Stop() }()
	capacity := func(want int) func() bool {
		return func() bool {
			session.mu.Lock()
			defer session.mu.Unlock()
			return session.capacity == want
		}
	}
	session.messages <- nil // The initial statistics are handled
	if err := poolMgr.Enable("a"); err != nil {
		t.Fatal(err)
	}
	session.messages <- nil
	eventually(t, "a request with the capacity of the enabled pool", capacity(3))

	// The answer is empty, and the regular check does not run
	if err := poolMgr.Pause(); err != nil {
		t.Fatal(err)
	}
	session.messages <- nil
	eventually(t, "a request without capacity", capacity(0))

	job := scaleset.JobMessageBase{RunnerRequestID: 5}
	session.messages <- &scaleset.RunnerScaleSetMessage{
		MessageID:            1,
		Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: job}},
	}
	session.messages <- nil // It is still connected
	session.mu.Lock()
	if !slices.Equal(session.acquired, []int64{5}) || session.closed {
		t.Errorf("Expected job 5 in an open session, got %v, closed=%v", session.acquired, session.closed)
	}
	session.mu.Unlock()
	if n := runners.created.Load(); n != 0 {
		t.Errorf("Expected no runner, got %d", n)
	}

	if err := poolMgr.Resume(); err != nil {
		t.Fatal(err)
	}
	session.messages <- &scaleset.RunnerScaleSetMessage{MessageID: 2, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
	eventually(t, "a runner", func() bool { return runners.created.Load() == 1 })
}

func TestCurrentSession_Error(t *testing.T) {
	inner := &fakeSession{messages: make(chan *scaleset.RunnerScaleSetMessage, 1)}
	inner.messages <- nil
	s := currentSession{inner, func() (int, error) { return 0, errors.New("no database") }, logging.New("fatal")}
	if _, err := s.GetMessage(t.Context(), 0, 4); err != nil || inner.capacity != 4 {
		t.Errorf("Expected the last capacity, got %d, %v", inner.capacity, err)
	}
}
