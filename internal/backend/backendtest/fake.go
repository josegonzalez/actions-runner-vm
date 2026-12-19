package backendtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// Fake is a backend with one instance, whose only file is the log of the
// Actions runner. Methods that reading and deleting do not need panic.
type Fake struct {
	types.Backend

	mu      sync.Mutex
	log     string
	console string
	reads   int
	deletes int
	onRead  func(ctx context.Context) (*types.ExecResult, error)
}

// Backends returns a lookup that finds the backend under every name.
func (f *Fake) Backends() Backends { return Backends{f} }

// Backends finds the same backend under every name.
type Backends struct{ backend types.Backend }

// Get returns the backend.
func (b Backends) Get(name string) (types.Backend, error) { return b.backend, nil }

// Append adds to the runner's log.
func (f *Fake) Append(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log += text
}

// SetConsole sets the console log.
func (f *Fake) SetConsole(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.console = text
}

// OnRead replaces what reading the runner's log does.
func (f *Fake) OnRead(read func(ctx context.Context) (*types.ExecResult, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onRead = read
}

// Reads returns how many times the runner's log was read.
func (f *Fake) Reads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// Deletes returns how many times the instance was deleted.
func (f *Fake) Deletes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deletes
}

// Exec answers the command that reads the runner's log. Its last two arguments
// are the position to start at and the most bytes to return.
func (f *Fake) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (*types.ExecResult, error) {
	f.mu.Lock()
	f.reads++
	onRead := f.onRead
	f.mu.Unlock()
	if onRead != nil {
		return onRead(ctx)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	start, err := strconv.Atoi(cmd[len(cmd)-2])
	if err != nil {
		return nil, err
	}
	limit, err := strconv.Atoi(cmd[len(cmd)-1])
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deletes > 0 {
		return nil, errors.New("no such instance")
	}
	start = max(start, len(f.log)-limit)
	return &types.ExecResult{Stdout: fmt.Sprintf("%d\n%s", start, f.log[min(start, len(f.log)):])}, nil
}

// GetLogs returns the console log.
func (f *Fake) GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return io.NopCloser(strings.NewReader(f.console)), nil
}

// Delete deletes the instance.
func (f *Fake) Delete(ctx context.Context, id string, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	return nil
}
