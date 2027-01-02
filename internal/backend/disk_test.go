package backend

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
)

// fakeDisk returns its readings in turn, and the last one after that. A reading with
// hang blocks until release is closed.
type fakeDisk struct {
	mu       sync.Mutex
	readings []reading
	calls    int
	release  chan struct{}
}

type reading struct {
	free uint64
	err  error
	hang bool
}

func (f *fakeDisk) FreeDisk(context.Context) (uint64, string, error) {
	f.mu.Lock()
	r := f.readings[min(f.calls, len(f.readings)-1)]
	f.calls++
	f.mu.Unlock()
	if r.hang {
		<-f.release
	}
	return r.free, "/data", r.err
}

func (f *fakeDisk) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// diskCoordinator has backends with a min_free_disk_gb of 10 that read their free space
// with the fakes.
func diskCoordinator(fakes map[string]*fakeDisk) (*Coordinator, *syncBuffer) {
	out := &syncBuffer{}
	c := &Coordinator{
		disks:        make(map[string]*disk),
		log:          logging.NewWithOutput("info", out),
		diskInterval: time.Millisecond,
		diskLimit:    50 * time.Millisecond,
	}
	for name, f := range fakes {
		c.disks[name] = &disk{reader: f, min: 10 * gib, reading: make(chan struct{}, 1)}
	}
	return c, out
}

func TestReadDisks(t *testing.T) {
	failure := errors.New("failure")
	for _, tt := range []struct {
		name     string
		readings []reading
		low      []bool // After each reading
		logged   []string // Parts of each line, separated by |
	}{
		{
			name:     "below the limit",
			readings: []reading{{free: 9 * gib}},
			low:      []bool{true, true},
			logged:   []string{`"level":"warn","backend":"x","directory":"/data","free":"9.0 GB","min_free_disk_gb":10|"message":"Backend has less free disk space than min_free_disk_gb, creating no runners on it"`},
		},
		{
			name:     "at the limit",
			readings: []reading{{free: 10 * gib}},
			low:      []bool{false},
		},
		{
			name:     "enough again",
			readings: []reading{{free: 9 * gib}, {free: 11 * gib}, {free: 11 * gib}},
			low:      []bool{true, false, false},
			logged: []string{
				`"message":"Backend has less free disk space than min_free_disk_gb, creating no runners on it"`,
				`"level":"info","backend":"x","directory":"/data","free":"11.0 GB","min_free_disk_gb":10|"message":"Backend has enough free disk space again"`,
			},
		},
		{
			name:     "cannot be read",
			readings: []reading{{free: 9 * gib}, {err: failure}, {err: failure}, {err: failure}},
			low:      []bool{true, false, false, false},
			logged: []string{
				`"message":"Backend has less free disk space than min_free_disk_gb, creating no runners on it"`,
				`"level":"warn","error":"failure","backend":"x"|"message":"Failed to read the free disk space of a backend, creating runners as if there were enough"`,
			},
		},
		{
			name:     "read again after a failure",
			readings: []reading{{err: failure}, {free: 9 * gib}, {err: failure}},
			low:      []bool{false, true, false},
			logged: []string{
				`"message":"Failed to read the free disk space of a backend, creating runners as if there were enough"`,
				`"message":"Backend has less free disk space than min_free_disk_gb, creating no runners on it"`,
				`"message":"Failed to read the free disk space of a backend, creating runners as if there were enough"`,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, out := diskCoordinator(map[string]*fakeDisk{"x": {readings: tt.readings}})
			for i, want := range tt.low {
				c.ReadDisks(context.Background())
				if got := c.LowOnDisk("x"); got != want {
					t.Errorf("Reading %d: expected low %v, got %v", i+1, want, got)
				}
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if out.String() == "" {
				lines = nil
			}
			if len(lines) != len(tt.logged) {
				t.Fatalf("Expected %d log lines, got %q", len(tt.logged), out.String())
			}
			for i, want := range tt.logged {
				for _, part := range strings.Split(want, "|") {
					if !strings.Contains(lines[i], part) {
						t.Errorf("Expected line %d to contain %s, got %s", i+1, part, lines[i])
					}
				}
			}
		})
	}
}

// A file system that does not answer must not hold up the readings of others, and
// must not get a second reading meanwhile.
func TestReadDisks_Hangs(t *testing.T) {
	slow := &fakeDisk{readings: []reading{{hang: true}, {free: 9 * gib}}, release: make(chan struct{})}
	fast := &fakeDisk{readings: []reading{{free: 9 * gib}}}
	c, out := diskCoordinator(map[string]*fakeDisk{"slow": slow, "fast": fast})

	start := time.Now()
	c.ReadDisks(context.Background())
	if took := time.Since(start); took > time.Second {
		t.Errorf("Expected the readings to end at their limit, took %s", took)
	}
	if !c.LowOnDisk("fast") || c.LowOnDisk("slow") {
		t.Errorf("Expected only fast to be low, got fast %v and slow %v", c.LowOnDisk("fast"), c.LowOnDisk("slow"))
	}
	if !strings.Contains(out.String(), `"error":"took longer than 50ms","backend":"slow"`) {
		t.Errorf("Expected a warning about the limit, got %s", out.String())
	}

	c.ReadDisks(context.Background())
	if n := slow.count(); n != 1 {
		t.Errorf("Expected no second reading while the first has not returned, got %d", n)
	}
	if n := strings.Count(out.String(), "Failed to read"); n != 1 {
		t.Errorf("Expected one warning for failures in a row, got %d", n)
	}

	close(slow.release)
	for deadline := time.Now().Add(time.Second); len(c.disks["slow"].reading) > 0; {
		if time.Now().After(deadline) {
			t.Fatal("Expected the first reading to return")
		}
		time.Sleep(time.Millisecond)
	}
	c.ReadDisks(context.Background())
	if !c.LowOnDisk("slow") {
		t.Error("Expected the next reading after it returned to count")
	}
}

func TestWatchDisks(t *testing.T) {
	f := &fakeDisk{readings: []reading{{free: 20 * gib}, {free: 9 * gib}}}
	c, _ := diskCoordinator(map[string]*fakeDisk{"x": f})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.WatchDisks(ctx)
	}()

	for deadline := time.Now().Add(5 * time.Second); !c.LowOnDisk("x"); {
		if time.Now().After(deadline) {
			t.Fatal("Expected the readings to go on")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Expected WatchDisks to end with its context")
	}
}

func TestLowOnDisk_WithoutLimit(t *testing.T) {
	c, _ := diskCoordinator(nil)
	c.ReadDisks(context.Background())
	if c.LowOnDisk("x") {
		t.Error("Expected a backend without min_free_disk_gb never to be low")
	}
}

// Only orbstack backends with min_free_disk_gb are read. The reader is found before
// Instrument hides it.
func TestNewCoordinator_Disks(t *testing.T) {
	c, err := NewCoordinator([]config.BackendConfig{
		{Name: "limited", Type: "orbstack", MinFreeDiskGB: 40},
		{Name: "unlimited", Type: "orbstack"},
		{Name: "docker", Type: "docker"},
	}, metrics.New(), logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.disks) != 1 || c.disks["limited"] == nil || c.disks["limited"].min != 40*gib {
		t.Errorf("Expected only limited to be read, with 40 GB, got %v", c.disks)
	}
}
