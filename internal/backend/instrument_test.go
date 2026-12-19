package backend

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics/metricstest"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// stubBackend returns the same values from every method.
type stubBackend struct {
	instance *types.Instance
	result   *types.ExecResult
	logs     io.ReadCloser
	err      error
}

func (b *stubBackend) Type() types.BackendType                    { return types.BackendDocker }
func (b *stubBackend) Name() string                               { return "b1" }
func (b *stubBackend) InstanceSettings() []types.InstanceSetting  { return nil }
func (b *stubBackend) Initialize(context.Context) error           { return b.err }
func (b *stubBackend) Delete(context.Context, string, bool) error { return b.err }
func (b *stubBackend) Start(context.Context, string) error        { return b.err }
func (b *stubBackend) Stop(context.Context, string, bool) error   { return b.err }
func (b *stubBackend) Create(context.Context, types.InstanceSpec) (*types.Instance, error) {
	return b.instance, b.err
}
func (b *stubBackend) Get(context.Context, string) (*types.Instance, error) {
	return b.instance, b.err
}
func (b *stubBackend) Exec(context.Context, string, []string, io.Reader) (*types.ExecResult, error) {
	return b.result, b.err
}
func (b *stubBackend) WaitForReady(context.Context, string, time.Duration) error { return b.err }
func (b *stubBackend) GetLogs(context.Context, string, time.Time) (io.ReadCloser, error) {
	return b.logs, b.err
}
func (b *stubBackend) CopyFile(context.Context, string, io.Reader, string, int) error { return b.err }

// TestInstrument calls every operation of the interface, so that new ones are
// not forgotten.
func TestInstrument(t *testing.T) {
	contextType := reflect.TypeFor[context.Context]()
	for _, wantErr := range []error{nil, errors.New("failed")} {
		m := metrics.New()
		stub := &stubBackend{
			instance: &types.Instance{ID: "i"},
			// Exit codes belong to the command, not to the operation
			result: &types.ExecResult{ExitCode: 1},
			logs:   io.NopCloser(strings.NewReader("logs")),
			err:    wantErr,
		}
		plain, wrapped := reflect.ValueOf(stub), reflect.ValueOf(Instrument(stub, m))

		operations := 0
		api := reflect.TypeFor[types.Backend]()
		for i := range api.NumMethod() {
			method := api.Method(i)
			if method.Type.NumIn() == 0 || method.Type.In(0) != contextType {
				continue
			}
			operations++

			args := []reflect.Value{reflect.ValueOf(context.Background())}
			for j := 1; j < method.Type.NumIn(); j++ {
				args = append(args, reflect.Zero(method.Type.In(j)))
			}
			want, got := plain.MethodByName(method.Name).Call(args), wrapped.MethodByName(method.Name).Call(args)
			for j := range want {
				if want[j].Interface() != got[j].Interface() {
					t.Errorf("%s: expected the backend's results, got %v", method.Name, got[j])
				}
			}
		}

		recorded := 0
		for key, value := range metricstest.Gather(t, m) {
			if !strings.HasPrefix(key, "arvm_backend_operations_total") {
				continue
			}
			recorded++
			result := `result="success"`
			if wantErr != nil {
				result = `result="error"`
			}
			if value != 1 || !strings.Contains(key, result) || !strings.Contains(key, `backend="b1"`) {
				t.Errorf("Unexpected series %s %v", key, value)
			}
		}
		if operations == 0 || recorded != operations {
			t.Errorf("Expected %d operations to be recorded, got %d", operations, recorded)
		}
	}
}

func TestCoordinatorCountsOperations(t *testing.T) {
	m := metrics.New()
	c, err := NewCoordinator([]config.BackendConfig{{Name: "d1", Type: "docker"}}, m, logging.New("error"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Get("d1")
	if err != nil {
		t.Fatal(err)
	}

	// A canceled context keeps docker from being run
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.Stop(ctx, "x", true); err == nil {
		t.Error("Expected an error")
	}
	metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
		`arvm_backend_operations_total{backend="d1",operation="stop",result="canceled"}`: 1,
	})
}
