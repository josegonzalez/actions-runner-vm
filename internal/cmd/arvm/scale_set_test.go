package arvm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
)

type numbers = scaleset.RunnerScaleSetStatistic

// fakeScaleSets has the scale sets of a scope. The maps have IDs as keys.
type fakeScaleSets struct {
	sets       []scaleset.RunnerScaleSet
	listErr    error
	noNumbers  bool             // Whether the list leaves out the numbers
	later      map[int]*numbers // Numbers when a scale set is read by its ID
	inSession  map[int]*numbers // The same while a session is open
	openErrs   map[int]error
	closeErrs  map[int]error
	initial    map[int]*numbers // Numbers of a new session
	readErrs   map[int]error
	deleteErrs map[int]error
	renamed    map[int]string // Other names when a scale set is read by its ID
	onOpen     func()
	opened     []int
	closed     []int
	deleted    []int // Attempts
}

func (f *fakeScaleSets) ListRunnerScaleSets(ctx context.Context, group int) ([]scaleset.RunnerScaleSet, error) {
	sets := slices.Clone(f.sets)
	if f.noNumbers {
		for i := range sets {
			sets[i].Statistics = nil
		}
	}
	return sets, f.listErr
}

func (f *fakeScaleSets) GetRunnerScaleSetByID(ctx context.Context, id int) (*scaleset.RunnerScaleSet, error) {
	if err := errors.Join(ctx.Err(), f.readErrs[id]); err != nil {
		return nil, err
	}
	for _, set := range f.sets {
		if set.ID != id {
			continue
		}
		if n, ok := f.later[id]; ok {
			set.Statistics = n
		}
		if n, ok := f.inSession[id]; ok && slices.Contains(f.opened, id) {
			set.Statistics = n
		}
		if name, ok := f.renamed[id]; ok {
			set.Name = name
		}
		return &set, nil
	}
	return nil, github.ErrScaleSetGone
}

type fakeSession struct {
	api *fakeScaleSets
	id  int
}

func (s fakeSession) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{Statistics: s.api.initial[s.id]}
}

func (s fakeSession) Close(ctx context.Context) error {
	s.api.closed = append(s.api.closed, s.id)
	return errors.Join(ctx.Err(), s.api.closeErrs[s.id])
}

func (f *fakeScaleSets) OpenSession(ctx context.Context, id int) (github.ScaleSetSession, error) {
	if err := f.openErrs[id]; err != nil {
		return nil, err
	}
	f.opened = append(f.opened, id)
	if f.onOpen != nil {
		f.onOpen()
	}
	return fakeSession{f, id}, nil
}

func (f *fakeScaleSets) DeleteRunnerScaleSet(ctx context.Context, id int) error {
	f.deleted = append(f.deleted, id)
	return f.deleteErrs[id]
}

var pruneConfig = &config.Config{
	GitHub: config.GitHubConfig{ScaleSetPrefix: "arvm", Scope: config.ScopeConfig{Type: "organization", Name: "my-org"}},
	Pools:  []config.PoolConfig{{Name: "p1", Labels: []string{"Linux", "x64"}}},
}

// usedScaleSet is the name for the labels of pruneConfig's pool.
const usedScaleSet = "arvm-185153574e31"

func testSet(id int, name string, n *numbers) scaleset.RunnerScaleSet {
	return scaleset.RunnerScaleSet{
		ID: id, Name: name, RunnerGroupID: 1, Labels: []scaleset.Label{{Name: "old"}},
		CreatedOn: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Statistics: n,
	}
}

func TestScaleSetPrune(t *testing.T) {
	const b, c = "arvm-bbbbbbbbbbbb", "arvm-cccccccccccc"
	used := testSet(1, usedScaleSet, &numbers{})
	one := func(n *numbers) []scaleset.RunnerScaleSet { return []scaleset.RunnerScaleSet{used, testSet(2, b, n)} }
	two := []scaleset.RunnerScaleSet{used, testSet(2, b, &numbers{}), testSet(3, c, &numbers{})}
	failure := errors.New("status=\"500 Internal Server Error\"\x1b[2J")
	first := func(err error) map[int]error { return map[int]error{2: err} }

	for _, tt := range []struct {
		name            string
		api             *fakeScaleSets
		answer          string
		noTerminal, yes bool
		opened, deleted []int
		fails           bool
		want, without   []string // In the output
	}{
		{name: "none unused", api: &fakeScaleSets{sets: []scaleset.RunnerScaleSet{used}}, want: []string{"No unused scale sets", "my-org"}, without: []string{"[y/N]"}},
		{name: "one unused", api: &fakeScaleSets{sets: one(&numbers{})}, answer: "y\n", opened: []int{2}, deleted: []int{2},
			want:    []string{b + `  "old"   2026-01-02  0             0        yes`, `Delete 1 scale set in my-org? Another arvm server with the prefix "arvm" may use it. [y/N]`, "Deleted " + b},
			without: []string{usedScaleSet, "waiting"}},
		{name: "other prefixes", api: &fakeScaleSets{sets: []scaleset.RunnerScaleSet{
			testSet(2, "arvm-pi-bbbbbbbbbbbb", &numbers{}), testSet(3, "arvm-test", &numbers{}), testSet(4, "other-bbbbbbbbbbbb", &numbers{}),
			testSet(5, "arvm-bbbbbbbbbbbbb", &numbers{}), testSet(6, "arvm-BBBBBBBBBBBB", &numbers{}), testSet(7, "arvm-bbbbbbbbbbbb\n", &numbers{}), testSet(8, "my-arvm-bbbbbbbbbbbb", &numbers{}),
		}}, yes: true, want: []string{"No unused scale sets"}},

		{name: "registered runner", api: &fakeScaleSets{sets: one(&numbers{TotalRegisteredRunners: 1})}, yes: true, want: []string{b, "no, it has registered runners", "Nothing to delete"}},
		{name: "running job", api: &fakeScaleSets{sets: one(&numbers{TotalAssignedJobs: 1, TotalRunningJobs: 1})}, yes: true, want: []string{b, "no, it has running jobs"}},
		{name: "busy runner", api: &fakeScaleSets{sets: one(&numbers{TotalBusyRunners: 1})}, yes: true, want: []string{b, "no, it has running jobs"}},
		{name: "no numbers", api: &fakeScaleSets{sets: one(nil)}, yes: true, want: []string{b, "no, GitHub does not say"}},
		{name: "in use, with a terminal", api: &fakeScaleSets{sets: one(&numbers{TotalRegisteredRunners: 1})}, answer: "y\n", without: []string{"[y/N]"}},
		{name: "in use, without a terminal", api: &fakeScaleSets{sets: one(&numbers{TotalRegisteredRunners: 1})}, noTerminal: true},
		{name: "numbers only by ID", api: &fakeScaleSets{sets: one(&numbers{}), noNumbers: true}, answer: "yes\n", opened: []int{2}, deleted: []int{2}},
		{name: "in use, only by ID", api: &fakeScaleSets{sets: one(&numbers{TotalRegisteredRunners: 1}), noNumbers: true}, yes: true, want: []string{"registered runners"}},

		{name: "answer YES", api: &fakeScaleSets{sets: two}, answer: " YES \n", opened: []int{2, 3}, deleted: []int{2, 3}, want: []string{"Delete 2 scale sets in my-org?", "may use them."}},
		{name: "answer n", api: &fakeScaleSets{sets: two}, answer: "n\n", want: []string{"[y/N]", "Nothing was deleted"}},
		{name: "answer yep", api: &fakeScaleSets{sets: two}, answer: "yep\n"},
		{name: "empty line", api: &fakeScaleSets{sets: two}, answer: "\n"},
		{name: "end of the input", api: &fakeScaleSets{sets: two}},
		{name: "end of the input after y", api: &fakeScaleSets{sets: two}, answer: "y"},
		{name: "no terminal", api: &fakeScaleSets{sets: two}, answer: "y\n", noTerminal: true, fails: true, want: []string{b}, without: []string{"[y/N]"}},
		{name: "no terminal and --yes", api: &fakeScaleSets{sets: two}, noTerminal: true, yes: true, opened: []int{2, 3}, deleted: []int{2, 3}, want: []string{"Delete 2 scale sets"}, without: []string{"[y/N]"}},

		{name: "runner registers in the meantime", api: &fakeScaleSets{sets: two, later: map[int]*numbers{2: {TotalRegisteredRunners: 1}}}, answer: "y\n", opened: []int{3}, deleted: []int{3}, want: []string{"Kept " + b + ": it has registered runners"}},
		{name: "runner registers before the session", api: &fakeScaleSets{sets: two, inSession: map[int]*numbers{2: {TotalRegisteredRunners: 1}}}, answer: "y\n", opened: []int{2, 3}, deleted: []int{3}, want: []string{"Kept " + b}},
		{name: "no numbers in the meantime", api: &fakeScaleSets{sets: two, later: map[int]*numbers{2: nil}}, answer: "y\n", opened: []int{2, 3}, deleted: []int{3}, want: []string{"Kept " + b}},
		{name: "another scale set with the ID", api: &fakeScaleSets{sets: two, renamed: map[int]string{2: "arvm-pi-bbbbbbbbbbbb"}}, yes: true, opened: []int{3}, deleted: []int{3}, fails: true},
		{name: "cannot be read again", api: &fakeScaleSets{sets: two, readErrs: first(failure)}, yes: true, opened: []int{3}, deleted: []int{3}, fails: true, want: []string{"Failed to delete " + b}},

		{name: "another server is connected", api: &fakeScaleSets{sets: two, openErrs: first(github.ErrScaleSetConnected)}, yes: true, opened: []int{3}, deleted: []int{3}, want: []string{"Kept " + b + ": an arvm server is connected"}},
		{name: "session fails", api: &fakeScaleSets{sets: two, openErrs: first(failure)}, yes: true, opened: []int{3}, deleted: []int{3}, fails: true, want: []string{"Failed to delete " + b}},
		{name: "session cannot be closed", api: &fakeScaleSets{sets: two, closeErrs: first(failure)}, yes: true, opened: []int{2, 3}, deleted: []int{3}, fails: true, want: []string{"Failed to delete " + b}},

		{name: "first fails", api: &fakeScaleSets{sets: two, deleteErrs: first(failure)}, answer: "y\n", opened: []int{2, 3}, deleted: []int{2, 3}, fails: true, want: []string{"Failed to delete " + b, "Deleted " + c}, without: []string{"\x1b"}},
		{name: "first is gone", api: &fakeScaleSets{sets: two, deleteErrs: first(github.ErrScaleSetGone)}, answer: "y\n", opened: []int{2, 3}, deleted: []int{2, 3}, want: []string{"Deleted " + b, "Deleted " + c}},
		{name: "first is gone before", api: &fakeScaleSets{sets: two, readErrs: first(github.ErrScaleSetGone)}, answer: "y\n", opened: []int{3}, deleted: []int{3}, want: []string{"Deleted " + b, "Deleted " + c}},

		{name: "waiting jobs", api: &fakeScaleSets{sets: one(&numbers{TotalAssignedJobs: 2})}, answer: "y\n", opened: []int{2}, deleted: []int{2}, want: []string{"2 waiting jobs may have to be run again."}},
		{name: "waiting jobs with --yes", api: &fakeScaleSets{sets: one(&numbers{TotalAssignedJobs: 2})}, yes: true, opened: []int{2}, deleted: []int{2}, want: []string{"2 waiting jobs may have to be run again."}},
		{name: "available and acquired jobs", api: &fakeScaleSets{sets: one(&numbers{TotalAvailableJobs: 2, TotalAcquiredJobs: 1})}, answer: "y\n", opened: []int{2}, deleted: []int{2},
			want: []string{"2026-01-02  3 ", "3 waiting jobs may have to be run again."}},
		{name: "available jobs with --yes", api: &fakeScaleSets{sets: one(&numbers{TotalAvailableJobs: 1})}, yes: true, opened: []int{2}, deleted: []int{2}, want: []string{"1 waiting job may have to be run again."}},
		{name: "more available jobs", api: &fakeScaleSets{sets: two, later: map[int]*numbers{2: {TotalAvailableJobs: 1}}}, answer: "y\n", opened: []int{3}, deleted: []int{3}, want: []string{"Kept " + b + ": more jobs wait for it"}},
		{name: "more acquired jobs", api: &fakeScaleSets{sets: two, inSession: map[int]*numbers{2: {TotalAcquiredJobs: 1}}}, yes: true, opened: []int{2, 3}, deleted: []int{3}, want: []string{"Kept " + b}},
		{name: "more waiting jobs", api: &fakeScaleSets{sets: two, later: map[int]*numbers{2: {TotalAssignedJobs: 1}}}, answer: "y\n", opened: []int{3}, deleted: []int{3}, want: []string{"Kept " + b + ": more jobs wait for it"}},
		{name: "more waiting jobs with --yes", api: &fakeScaleSets{sets: two, inSession: map[int]*numbers{2: {TotalAssignedJobs: 1}}}, yes: true, opened: []int{2, 3}, deleted: []int{3}, want: []string{"Kept " + b}},

		{name: "more running than assigned jobs", api: &fakeScaleSets{sets: one(&numbers{TotalAvailableJobs: 2, TotalAssignedJobs: 1, TotalRunningJobs: 3})}, yes: true,
			want: []string{"2026-01-02  2  ", "no, it has running jobs"}},
		{name: "invalid numbers next to waiting jobs", api: &fakeScaleSets{sets: []scaleset.RunnerScaleSet{used, testSet(2, b, &numbers{TotalAvailableJobs: -3}), testSet(3, c, &numbers{TotalAvailableJobs: 3})}},
			answer: "y\n", opened: []int{3}, deleted: []int{3}, want: []string{"unknown", "Delete 1 scale set in my-org? 3 waiting jobs may", "Deleted " + c}, without: []string{"Deleted " + b}},
		{name: "invalid numbers in the meantime", api: &fakeScaleSets{sets: two, later: map[int]*numbers{2: {TotalAvailableJobs: -1}}}, yes: true, opened: []int{3}, deleted: []int{3}, want: []string{"Kept " + b}},
		{name: "invalid numbers in the session", api: &fakeScaleSets{sets: two, inSession: map[int]*numbers{2: {TotalAvailableJobs: -1}}, initial: map[int]*numbers{2: {}}}, yes: true, opened: []int{2, 3}, deleted: []int{3}, want: []string{"Kept " + b}},
		{name: "invalid numbers of the session", api: &fakeScaleSets{sets: two, initial: map[int]*numbers{2: {TotalAvailableJobs: -1}}}, yes: true, opened: []int{2, 3}, deleted: []int{3}, want: []string{"Kept " + b}},

		{name: "list fails", api: &fakeScaleSets{listErr: failure}, yes: true, fails: true},
		{name: "numbers fail", api: &fakeScaleSets{sets: two, noNumbers: true, readErrs: first(failure)}, yes: true, fails: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := pruner{api: tt.api, in: strings.NewReader(tt.answer), out: &out, terminal: !tt.noTerminal, yes: tt.yes}.run(context.Background(), pruneConfig)
			if (err != nil) != tt.fails {
				t.Errorf("Expected an error: %t, got %v", tt.fails, err)
			}
			if !slices.Equal(tt.api.deleted, tt.deleted) {
				t.Errorf("Expected %v to be deleted, got %v", tt.deleted, tt.api.deleted)
			}
			if !slices.Equal(tt.api.opened, tt.opened) || !slices.Equal(tt.api.closed, tt.opened) {
				t.Errorf("Expected sessions for %v, got %v opened and %v closed", tt.opened, tt.api.opened, tt.api.closed)
			}
			for _, want := range tt.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("Expected %q in the output, got %s", want, out.String())
				}
			}
			for _, without := range tt.without {
				if strings.Contains(out.String(), without) {
					t.Errorf("Expected no %q in the output, got %s", without, out.String())
				}
			}
		})
	}
}

func TestScaleSetPrune_InvalidNumbers(t *testing.T) {
	for name, tt := range map[string]struct {
		n     numbers
		valid bool
	}{
		"available":          {n: numbers{TotalAvailableJobs: -1}},
		"acquired":           {n: numbers{TotalAcquiredJobs: -1}},
		"assigned":           {n: numbers{TotalAssignedJobs: -1}},
		"running":            {n: numbers{TotalRunningJobs: -1}},
		"registered":         {n: numbers{TotalRegisteredRunners: -1}},
		"busy":               {n: numbers{TotalBusyRunners: -1}},
		"idle":               {n: numbers{TotalIdleRunners: -1}},
		"sum over the limit": {n: numbers{TotalAvailableJobs: math.MaxInt, TotalAcquiredJobs: 1}},
		"too high":           {n: numbers{TotalAvailableJobs: 1_000_001}},
		"highest":            {n: numbers{TotalAvailableJobs: 1_000_000}, valid: true},
	} {
		for _, noNumbers := range []bool{false, true} { // Whether they are only there by ID
			t.Run(fmt.Sprintf("%s, only by ID: %t", name, noNumbers), func(t *testing.T) {
				api := &fakeScaleSets{sets: []scaleset.RunnerScaleSet{testSet(2, "arvm-bbbbbbbbbbbb", &tt.n)}, noNumbers: noNumbers}
				var out bytes.Buffer
				if err := (pruner{api: api, in: strings.NewReader(""), out: &out, yes: true}).run(context.Background(), pruneConfig); err != nil {
					t.Fatal(err)
				}
				unknown := strings.Contains(out.String(), "2026-01-02  unknown       unknown  no, GitHub does not say")
				if unknown == tt.valid || (len(api.deleted) == 1) != tt.valid || (len(api.opened) == 1) != tt.valid {
					t.Errorf("Expected valid numbers: %t, got %v deleted and %s", tt.valid, api.deleted, out.String())
				}
			})
		}
	}
}

func TestScaleSetPrune_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	api := &fakeScaleSets{sets: []scaleset.RunnerScaleSet{testSet(2, "arvm-bbbbbbbbbbbb", &numbers{}), testSet(3, "arvm-cccccccccccc", &numbers{})}, onOpen: cancel}
	var out bytes.Buffer
	err := pruner{api: api, in: strings.NewReader(""), out: &out, yes: true}.run(ctx, pruneConfig)
	if err == nil || len(api.deleted) != 0 || !slices.Equal(api.opened, []int{2}) || !slices.Equal(api.closed, []int{2}) {
		t.Errorf("Expected only a closed session, got %v, %v opened, %v closed, %v deleted", err, api.opened, api.closed, api.deleted)
	}
	// The time limit of the fake session fails if its context was canceled
	if strings.Contains(out.String(), "failed to close") {
		t.Errorf("Expected the session to be closed with a context of its own, got %s", out.String())
	}
}

// A dot in the prefix is not a pattern.
func TestScaleSetPrune_PrefixWithDot(t *testing.T) {
	cfg := *pruneConfig
	cfg.GitHub.ScaleSetPrefix = "arvm.pi"
	api := &fakeScaleSets{sets: []scaleset.RunnerScaleSet{testSet(2, "arvmxpi-bbbbbbbbbbbb", &numbers{}), testSet(3, "arvm.pi-bbbbbbbbbbbb", &numbers{})}}
	if err := (pruner{api: api, in: strings.NewReader(""), out: &bytes.Buffer{}, yes: true}).run(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(api.deleted, []int{3}) {
		t.Errorf("Expected only 3 to be deleted, got %v", api.deleted)
	}
}

func TestScaleSetPrune_TextFromGitHub(t *testing.T) {
	bad := errors.New("\x1b[2J\r\n\u202e" + strings.Repeat("x", 10000))
	set := testSet(2, "arvm-bbbbbbbbbbbb", &numbers{})
	set.Labels = []scaleset.Label{{Name: "a   2026-01-01   0"}, {Name: "b\"\x1b\n"}, {Name: strings.Repeat("c", 10000)}}
	sets := []scaleset.RunnerScaleSet{set}
	for _, tt := range []struct {
		name string
		api  *fakeScaleSets
	}{
		{"list", &fakeScaleSets{listErr: bad}},
		{"numbers", &fakeScaleSets{sets: sets, noNumbers: true, readErrs: map[int]error{2: bad}}},
		{"deletion", &fakeScaleSets{sets: sets, deleteErrs: map[int]error{2: bad}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := pruner{api: tt.api, in: strings.NewReader(""), out: &out, yes: true}.run(context.Background(), pruneConfig)
			if err == nil {
				t.Fatal("Expected an error")
			}
			text := out.String() + err.Error()
			if strings.ContainsAny(text, "\x1b\r\u202e") || strings.Contains(err.Error(), "\n") || len(text) > 4000 {
				t.Errorf("Expected short text without control characters, got %d bytes: %q", len(text), text)
			}
			if tt.name == "deletion" && !strings.Contains(text, `"a   2026-01-01   0","b\"\x1b\n","ccc`) {
				t.Errorf("Expected quoted labels, got %s", text)
			}
		})
	}
}

// arvm stays connected for disabled pools.
func TestScaleSetPrune_DisabledPool(t *testing.T) {
	disabled := false
	cfg := *pruneConfig
	cfg.Pools = []config.PoolConfig{{Name: "p1", Labels: []string{"Linux", "x64"}, Enabled: &disabled}}
	api := &fakeScaleSets{sets: []scaleset.RunnerScaleSet{testSet(1, usedScaleSet, &numbers{})}}
	var out bytes.Buffer
	if err := (pruner{api: api, in: strings.NewReader(""), out: &out, yes: true}).run(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(api.deleted) != 0 || !strings.Contains(out.String(), "No unused scale sets") {
		t.Errorf("Expected the scale set of a disabled pool to be kept, got %s", out.String())
	}
}

// A pool that moved to Gitea leaves its scale set behind, although a Gitea pool has
// the same labels now.
func TestScaleSetPrune_MovedPool(t *testing.T) {
	cfg := *pruneConfig
	cfg.Pools = []config.PoolConfig{{Name: "p1", Provider: config.ProviderGitea, Labels: []string{"Linux", "x64"}}}
	api := &fakeScaleSets{sets: []scaleset.RunnerScaleSet{testSet(1, usedScaleSet, &numbers{})}}
	if err := (pruner{api: api, in: strings.NewReader(""), out: &bytes.Buffer{}, yes: true}).run(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(api.deleted) != 1 {
		t.Errorf("Expected the scale set to be deleted, got %v", api.deleted)
	}
}

func TestScaleSetPrune_Config(t *testing.T) {
	isolate(t)
	const github = "github: {app_id: 1, installation_id: 2, private_key: k, scope: {type: organization, name: o}}\n"
	const backend = "backends:\n  - {name: b, type: docker}\n"
	const pools = "pools:\n  - {name: p, backend: b, labels: [x], instance: {image: i}}\n"
	for _, tt := range []struct{ name, config, want string }{
		{"no pools", github + backend, "at least one pool"},
		{"only gitea", "gitea: {url: 'https://gitea.example.com', token: t, scope: {type: instance}}\n" + backend + pools, "no github section"},
		{"bad key", github + backend + pools, "failed to initialize GitHub client"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := writeFile(t, tt.config, t.TempDir(), "config.yaml")
			if _, err := execute(t, "scale-set", "prune", "--config", path); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Expected %q, got %v", tt.want, err)
			}
		})
	}
}
