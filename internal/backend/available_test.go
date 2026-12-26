package backend

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/backendtest"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

var errHost = errors.New("connection refused")

// startingBackend is a backend that only is initialized.
type startingBackend struct {
	types.Backend
	initialize func(ctx context.Context) error
}

func (b startingBackend) Type() types.BackendType              { return types.BackendDocker }
func (b startingBackend) Initialize(ctx context.Context) error { return b.initialize(ctx) }

func works(context.Context) error { return nil }
func fails(context.Context) error { return errHost }

// blocks only ends with its context.
func blocks(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func slow(ctx context.Context) error {
	select {
	case <-time.After(20 * time.Second):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// syncBuffer is a log that goroutines can write to at the same time.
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

func startingCoordinator(backends map[string]func(ctx context.Context) error) (*Coordinator, *syncBuffer) {
	log := &syncBuffer{}
	c := &Coordinator{
		backends:        make(map[string]types.Backend),
		log:             logging.NewWithOutput("warn", log),
		initializeLimit: InitializeLimit,
		states:          make(map[string]state),
	}
	for name, initialize := range backends {
		c.backends[name] = startingBackend{initialize: initialize}
	}
	return c, log
}

func TestInitialize(t *testing.T) {
	type backends = map[string]func(ctx context.Context) error
	for _, tt := range []struct {
		name      string
		backends  backends
		available []string
		took      time.Duration
		log       string   // What the only line in the log has, or empty if there is none
		errs      []string // What the error has, or nil if there is none
	}{
		{"all work", backends{"x": works, "y": works}, []string{"x", "y"}, 0, "", nil},
		{"at the same time", backends{"x": slow, "y": slow}, []string{"x", "y"}, 20 * time.Second, "", nil},
		{"one fails", backends{"x": fails, "y": works}, []string{"y"}, 0, "failed to initialize backend x: connection refused", nil},
		{"one blocks", backends{"x": blocks, "y": works}, []string{"y"}, 30 * time.Second, "failed to initialize backend x: took longer than 30s", nil},
		{"both fail", backends{"x": fails, "y": blocks}, nil, 30 * time.Second, "", []string{"backend x: connection refused", "backend y: took longer"}},
		{"the only one fails", backends{"x": fails}, nil, 0, "", []string{"backend x: connection refused"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, log := startingCoordinator(tt.backends)
				start := time.Now()
				err := c.Initialize(t.Context())
				if took := time.Since(start); took != tt.took {
					t.Errorf("Expected %s, took %s", tt.took, took)
				}
				if (err != nil) != (tt.errs != nil) {
					t.Errorf("Unexpected error: %v", err)
				}
				for _, want := range tt.errs {
					if err != nil && !strings.Contains(err.Error(), want) {
						t.Errorf("Expected %q in %q", want, err)
					}
				}
				if lines := strings.Count(log.String(), "\n"); (lines == 1) != (tt.log != "") || lines > 1 || !strings.Contains(log.String(), tt.log) {
					t.Errorf("Expected one line with %q, got %s", tt.log, log)
				}
				for name := range tt.backends {
					want := slices.Contains(tt.available, name)
					if got := c.Available(name); got != want {
						t.Errorf("Expected available=%v for %s, got %v", want, name, got)
					}
					_, err := c.Get(name)
					if want != (err == nil) || (!want && (!errors.Is(err, types.ErrBackendUnavailable) || errors.Is(err, types.ErrBackendNotFound) || err.Error() != "backend "+name+" is unavailable")) {
						t.Errorf("Unexpected result for %s: %v", name, err)
					}
					if _, err := c.Configured(name); err != nil {
						t.Errorf("Expected %s to be found, got %v", name, err)
					}
				}
			})
		})
	}
}

func TestInitialize_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, _ := startingCoordinator(map[string]func(ctx context.Context) error{"x": works, "y": blocks})
	if err := c.Initialize(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Expected an error after a stop, got %v", err)
	}
}

func TestRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts []time.Duration
		start := time.Now()
		c, log := startingCoordinator(map[string]func(ctx context.Context) error{
			"x": func(context.Context) error {
				attempts = append(attempts, time.Since(start))
				if len(attempts) < 9 {
					return errHost
				}
				return nil
			},
			"y": works,
		})
		c.log = logging.NewWithOutput("info", log)
		if err := c.Initialize(t.Context()); err != nil {
			t.Fatal(err)
		}
		var prepared []string
		c.Retry(t.Context(), func(_ context.Context, name string) {
			prepared = append(prepared, name)
			if _, err := c.Get(name); err != nil || c.Available(name) {
				t.Errorf("Expected %s to work without being available, got %v, %v", name, err, c.Available(name))
			}
		})

		want := []time.Duration{0, 10, 30, 70, 150, 310, 610, 910, 1210}
		for i := range want {
			want[i] *= time.Second
		}
		if !slices.Equal(attempts, want) {
			t.Errorf("Expected attempts after %v, got %v", want, attempts)
		}
		if !slices.Equal(prepared, []string{"x"}) || !c.Available("x") {
			t.Errorf("Expected only x to be prepared and to be available, got %v, %v", prepared, c.Available("x"))
		}
		if !strings.Contains(log.String(), "Backend is available now") {
			t.Errorf("Expected a line in the log, got %s", log)
		}
	})
}

// When arvm stops, nothing may be left once Retry has returned.
func TestRetry_Canceled(t *testing.T) {
	for _, tt := range []struct {
		name     string
		second   func(ctx context.Context) error
		prepares bool
	}{
		{"waiting", nil, false},
		{"attempt", blocks, false},
		{"prepare", works, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				attempts, ended := 0, 0
				c, log := startingCoordinator(map[string]func(ctx context.Context) error{
					"x": func(ctx context.Context) error {
						mu.Lock()
						attempts++
						first := attempts == 1
						mu.Unlock()
						if first {
							return errHost
						}
						err := tt.second(ctx)
						time.Sleep(time.Second) // The command takes a moment to end
						mu.Lock()
						defer mu.Unlock()
						ended++
						return err
					},
					"y": works,
				})
				if err := c.Initialize(t.Context()); err != nil {
					t.Fatal(err)
				}
				lines := log.String()

				ctx, cancel := context.WithCancel(t.Context())
				stop := 15 * time.Second
				if tt.second == nil {
					stop = 5 * time.Second
				}
				time.AfterFunc(stop, cancel)
				prepared := false
				c.Retry(ctx, func(ctx context.Context, _ string) {
					prepared = true
					<-ctx.Done()
				})

				if attempts-ended != 1 || (tt.second != nil) != (ended == 1) {
					t.Errorf("Expected no attempt to be left, got %d of which %d ended", attempts, ended)
				}
				if prepared != tt.prepares || c.Available("x") {
					t.Errorf("Expected prepared=%v and x to stay unavailable, got %v, %v", tt.prepares, prepared, c.Available("x"))
				}
				if log.String() != lines {
					t.Errorf("Expected nothing in the log, got %s", log)
				}
			})
		})
	}
}

// Whether a backend works does not change which settings it ignores.
func TestWarnIgnoredSettings_Unavailable(t *testing.T) {
	c, log := startingCoordinator(nil)
	c.backends["x"] = settingsBackend{&backendtest.Fake{}}
	c.setState("x", unavailable)
	c.WarnIgnoredSettings([]config.PoolConfig{{Name: "p1", Backend: "x", Instance: config.InstanceConfig{Arch: "arm64"}}})
	if !strings.Contains(log.String(), "Backend ignores this instance setting") {
		t.Errorf("Expected a warning, got %s", log)
	}
}

type settingsBackend struct{ types.Backend }

func (settingsBackend) Type() types.BackendType                   { return types.BackendDocker }
func (settingsBackend) InstanceSettings() []types.InstanceSetting { return nil }
