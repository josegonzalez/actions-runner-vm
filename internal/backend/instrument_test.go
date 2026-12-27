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
func (b *stubBackend) List(context.Context) ([]types.ListedInstance, error) {
	return []types.ListedInstance{{ID: "i"}}, b.err
}
func (b *stubBackend) Exec(context.Context, string, []string, io.Reader) (*types.ExecResult, error) {
	return b.result, b.err
}
func (b *stubBackend) Command(string, []string, bool) ([]string, error)          { return nil, b.err }
func (b *stubBackend) WaitForReady(context.Context, string, time.Duration) error { return b.err }
func (b *stubBackend) GetLogs(context.Context, string, time.Time) (io.ReadCloser, error) {
	return b.logs, b.err
}
func (b *stubBackend) CopyFile(context.Context, string, io.Reader, string, int) error { return b.err }

// stubLocal is a stubBackend that creates instances without a server.
type stubLocal struct{ *stubBackend }

func (stubLocal) CreatesLocally() bool            { return true }
func (stubLocal) OnThisHost(context.Context) bool { return true }

// stubRemote is a stubBackend that can say that its instances are on another host.
type stubRemote struct{ *stubBackend }

func (stubRemote) OnThisHost(context.Context) bool { return false }

func TestInstrumentCreatesLocally(t *testing.T) {
	stub := &stubBackend{}
	for name, tc := range map[string]struct {
		b    types.Backend
		want bool
	}{"local": {stubLocal{stub}, true}, "server": {stub, false}, "remote": {stubRemote{stub}, false}, "cloner": {stubCloner{stub}, false}} {
		local, ok := Instrument(tc.b, metrics.New()).(types.LocalCreator)
		if !ok || local.CreatesLocally() != tc.want {
			t.Errorf("%s: expected %v, got %v", name, tc.want, !tc.want)
		}
		host, ok := Instrument(tc.b, metrics.New()).(types.LocalInstances)
		if !ok || host.OnThisHost(t.Context()) != tc.want {
			t.Errorf("%s: expected instances on this host: %v", name, tc.want)
		}
	}
}

// stubMeter is a stubBackend that measures disks.
type stubMeter struct{ *stubBackend }

func (stubMeter) MeasuresDisk() bool                               { return true }
func (b stubMeter) DiskUse(context.Context, string) (int64, error) { return 7, b.err }

func TestInstrumentDiskUse(t *testing.T) {
	stub := &stubBackend{}
	for name, b := range map[string]types.Backend{"none": stub, "cloner": stubCloner{stub}} {
		meter, ok := Instrument(b, metrics.New()).(types.DiskMeter)
		if !ok || meter.MeasuresDisk() {
			t.Errorf("%s: expected that it does not measure disks", name)
		}
		if _, err := meter.DiskUse(t.Context(), "r1"); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	meter, ok := Instrument(stubMeter{stub}, metrics.New()).(types.DiskMeter)
	if !ok || !meter.MeasuresDisk() {
		t.Fatal("Expected that it measures disks")
	}
	if size, err := meter.DiskUse(t.Context(), "r1"); err != nil || size != 7 {
		t.Errorf("Expected 7 bytes, got %d, %v", size, err)
	}
}

// stubCloner is a stubBackend that supports cloning.
type stubCloner struct{ *stubBackend }

func (b stubCloner) BaseKey(types.InstanceSpec) (string, error) { return "key", b.err }
func (b stubCloner) ListBases(context.Context) ([]string, error) {
	return []string{"base"}, b.err
}
func (b stubCloner) SealBase(context.Context, string, string) error { return b.err }
func (b stubCloner) Clone(context.Context, string, types.InstanceSpec) (*types.Instance, error) {
	return b.instance, b.err
}

func TestInstrument(t *testing.T) {
	testInstrument(t, reflect.TypeFor[types.Backend](), func(b *stubBackend) types.Backend { return b })
}

func TestInstrumentCloner(t *testing.T) {
	testInstrument(t, reflect.TypeFor[types.Cloner](), func(b *stubBackend) types.Backend { return stubCloner{b} })

	m := metrics.New()
	if _, ok := Instrument(&stubBackend{}, m).(types.Cloner); ok {
		t.Error("Expected a backend without cloning to stay one")
	}
	b, ok := Instrument(stubCloner{&stubBackend{}}, m).(types.Cloner)
	if !ok {
		t.Fatal("Expected a backend with cloning to stay one")
	}
	ctx := context.Background()
	key, err := b.BaseKey(types.InstanceSpec{})
	if key != "key" || err != nil {
		t.Errorf("Expected the backend's key, got %q and %v", key, err)
	}
	_, listErr := b.ListBases(ctx)
	sealErr := b.SealBase(ctx, "a", "b")
	_, cloneErr := b.Clone(ctx, "b", types.InstanceSpec{})
	if err := errors.Join(listErr, sealErr, cloneErr); err != nil {
		t.Error(err)
	}
	metricstest.Gather(t, m).Check(t, "arvm_", metricstest.Series{
		`arvm_backend_operations_total{backend="b1",operation="list_bases",result="success"}`: 1,
		`arvm_backend_operations_total{backend="b1",operation="seal_base",result="success"}`:  1,
		`arvm_backend_operations_total{backend="b1",operation="clone",result="success"}`:      1,
	})
}

// testInstrument calls every operation of an interface, so that new ones are
// not forgotten.
func testInstrument(t *testing.T, api reflect.Type, newBackend func(b *stubBackend) types.Backend) {
	contextType := reflect.TypeFor[context.Context]()
	for _, wantErr := range []error{nil, errors.New("failed")} {
		m := metrics.New()
		stub := newBackend(&stubBackend{
			instance: &types.Instance{ID: "i"},
			// Exit codes belong to the command, not to the operation
			result: &types.ExecResult{ExitCode: 1},
			logs:   io.NopCloser(strings.NewReader("logs")),
			err:    wantErr,
		})
		plain, wrapped := reflect.ValueOf(stub), reflect.ValueOf(Instrument(stub, m))

		operations := 0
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
				if !reflect.DeepEqual(want[j].Interface(), got[j].Interface()) {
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
