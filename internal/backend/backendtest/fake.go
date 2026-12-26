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
	usage   string
	console string
	reads   int
	deletes int
	onRead  func(ctx context.Context) (*types.ExecResult, error)

	onDelete func(ctx context.Context) error
}

// Backends returns a lookup that finds the backend under every name.
func (f *Fake) Backends() Backends { return Backends{f} }

// Backends finds the same backend under every name.
type Backends struct{ backend types.Backend }

// Get returns the backend.
func (b Backends) Get(name string) (types.Backend, error) { return b.backend, nil }

// Configured returns the backend.
func (b Backends) Configured(name string) (types.Backend, error) { return b.backend, nil }

// Append adds to the runner's log.
func (f *Fake) Append(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log += text
}

// SetUsage sets the content of the file with what the job used.
func (f *Fake) SetUsage(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usage = line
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

// OnDelete sets what runs before the instance is deleted. An error prevents the
// deletion.
func (f *Fake) OnDelete(onDelete func(ctx context.Context) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onDelete = onDelete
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

// Type returns a type of its own.
func (f *Fake) Type() types.BackendType { return "fake" }

// Exec answers the commands that read the runner's log. The last two arguments are
// the position to start at and the most bytes to return. The command for the end of a
// runner, whose $0 is "end", has the most bytes after the file, and there is nothing
// but the log and what the job used.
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

	end := cmd[3] == "end"
	position, most := cmd[len(cmd)-2], cmd[len(cmd)-1]
	if end {
		position, most = "0", cmd[5]
	}
	start, err := strconv.Atoi(position)
	if err != nil {
		return nil, err
	}
	limit, err := strconv.Atoi(most)
	if err != nil {
		return nil, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deletes > 0 {
		return nil, errors.New("no such instance")
	}
	start = max(start, len(f.log)-limit)
	text := f.log[min(start, len(f.log)):]
	if end {
		return &types.ExecResult{Stdout: fmt.Sprintf("%d %d 0 0 0 0 0\n%s\n%s", start, len(text), f.usage, text)}, nil
	}
	return &types.ExecResult{Stdout: fmt.Sprintf("%d\n%s", start, text)}, nil
}

// GetLogs returns the console log.
func (f *Fake) GetLogs(ctx context.Context, id string, since time.Time) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return io.NopCloser(strings.NewReader(f.console)), nil
}

// Get returns the instance until it is deleted.
func (f *Fake) Get(ctx context.Context, id string) (*types.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deletes > 0 {
		return nil, types.ErrInstanceNotFound
	}
	return &types.Instance{ID: id, Name: id, Status: types.StatusRunning}, nil
}

// Delete deletes the instance.
func (f *Fake) Delete(ctx context.Context, id string, force bool) error {
	f.mu.Lock()
	onDelete := f.onDelete
	f.mu.Unlock()
	if onDelete != nil {
		if err := onDelete(ctx); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	return nil
}
