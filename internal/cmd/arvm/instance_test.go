package arvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	thisServer    = "aaaaaaaaaaaaaaaa"
	anotherServer = "bbbbbbbbbbbbbbbb"
)

// pruneBackend has instances. Lists after the first can differ.
type pruneBackend struct {
	types.Backend
	instances []types.ListedInstance
	listErrs  []error // By list, the last one also counts for later ones
	deleteErr error
	getErr    error
	onDelete  func()
	lists     int
	deleted   []string
}

func (b *pruneBackend) List(context.Context) ([]types.ListedInstance, error) {
	b.lists++
	list := slices.Clone(b.instances)
	for i := range list {
		if list[i].CreatedAt.IsZero() {
			continue
		}
		// Each answer of a backend is parsed again, so that equal times have different zones
		at, err := time.Parse(time.RFC3339, list[i].CreatedAt.Format(time.RFC3339))
		if err != nil {
			return nil, err
		}
		list[i].CreatedAt = at
	}
	if len(b.listErrs) == 0 {
		return list, nil
	}
	return list, b.listErrs[min(b.lists, len(b.listErrs))-1]
}

func (b *pruneBackend) Get(context.Context, string) (*types.Instance, error) {
	return &types.Instance{}, b.getErr
}

func (b *pruneBackend) Delete(_ context.Context, id string, _ bool) error {
	b.deleted = append(b.deleted, id)
	if b.onDelete != nil {
		b.onDelete()
	}
	return b.deleteErr
}

// answerReader is a terminal with an answer. Something can happen before it is given.
type answerReader struct {
	io.Reader
	before func()
}

func (r *answerReader) Read(p []byte) (int, error) {
	if r.before != nil {
		r.before()
		r.before = nil
	}
	return r.Reader.Read(p)
}

func nth(n int) string { return fmt.Sprintf("arvm-l-%08d", n*11111111) }

func pruned(name, mark string) types.ListedInstance {
	at, err := time.Parse(time.RFC3339, "2026-12-23T14:05:06+05:30")
	if err != nil {
		panic(err)
	}
	return types.ListedInstance{ID: "id-" + name, Name: name, Mark: mark, CreatedAt: at}
}

func own(name string) string { return thisServer + "/" + name }

type pruneTest struct {
	*testing.T
	path     string // Of the database
	config   string
	a        *pruneBackend
	backends map[string]types.Backend
	before   func() // Runs when the answer is read
}

// newPruneTest has a database with the ID thisServer, and the backend a with one instance
// of each kind.
func newPruneTest(t *testing.T) *pruneTest {
	t.Helper()
	fakeOwnership(t, 1000, nil, nil)
	pt := &pruneTest{T: t, path: filepath.Join(t.TempDir(), "state.db"), a: &pruneBackend{instances: []types.ListedInstance{
		pruned(nth(1), own(nth(1))),
		pruned(nth(2), anotherServer+"/"+nth(2)),
		pruned(nth(3), ""),
		pruned("web", own(nth(1))),
		pruned(nth(4), own(nth(1))),
	}}}
	pt.backends = map[string]types.Backend{"a": pt.a}
	// The command must not need the key
	pt.config = writeFile(t, databaseConfig(pt.path)+`
github:
  app_id: 1
  installation_id: 2
  private_key_path: /missing/key.pem
  scope: {type: organization, name: o}
backends:
  - {name: a, type: docker}
pools:
  - {name: l, backend: a, labels: [linux], max_runners: 1, instance: {image: "x:1"}}
`, t.TempDir(), "config.yaml")

	savedHost, savedBackends := hostname, instanceBackends
	hostname = func() (string, error) { return "host", nil }
	instanceBackends = func(*config.Config) (map[string]types.Backend, error) { return pt.backends, nil }
	t.Cleanup(func() { hostname, instanceBackends = savedHost, savedBackends })
	pt.setServer(thisServer, "host")
	return pt
}

func (pt *pruneTest) change(f func(s *store.Store) error) {
	pt.Helper()
	s, err := store.New(pt.path)
	if err != nil {
		pt.Fatal(err)
	}
	if err := errors.Join(f(s), s.Close()); err != nil {
		pt.Fatal(err)
	}
}

func (pt *pruneTest) setServer(id, host string) {
	pt.Helper()
	pt.change(func(s *store.Store) error {
		file, err := store.DatabaseFile(pt.path, nil)
		if err != nil {
			return err
		}
		return s.SetSetting(store.SettingServerID, fmt.Sprintf(`{"id":%q,"host":%q,"file":%q}`, id, strconv.Quote(host), strconv.Quote(file)))
	})
}

func (pt *pruneTest) addRunner(name string) {
	pt.Helper()
	pt.change(func(s *store.Store) error {
		return s.CreateRunner(&store.Runner{ID: "x" + name, Name: name, PoolID: "l", BackendType: "a", State: "idle"})
	})
}

// run runs the command. A terminal is only there if there is an answer.
func (pt *pruneTest) run(answer string, args ...string) (string, error) {
	pt.Helper()
	saved := hasTerminal
	hasTerminal = func() bool { return answer != "" }
	rootCmd.SetIn(&answerReader{strings.NewReader(answer), pt.before})
	defer func() {
		hasTerminal = saved
		rootCmd.SetIn(nil)
		instancePruneYes, instancePruneCmd.SilenceUsage = false, false
		instancePruneCmd.Flags().Lookup("yes").Changed = false
	}()
	return execute(pt.T, append([]string{"instance", "prune", "--config", pt.config}, args...)...)
}

// want compares an error, "" for none, and the deleted instances of the backend a.
func (pt *pruneTest) want(err error, message string, deleted ...string) {
	pt.Helper()
	if got := fmt.Sprint(err); err == nil && message != "" || err != nil && got != message {
		pt.Errorf("Expected the error %q, got %v", message, err)
	}
	var ids []string
	for _, name := range deleted {
		ids = append(ids, "id-"+name)
	}
	if !slices.Equal(pt.a.deleted, ids) {
		pt.Errorf("Expected deletions of %q, got %q", ids, pt.a.deleted)
	}
}

func (pt *pruneTest) wantText(out string, lines ...string) {
	pt.Helper()
	for _, line := range lines {
		if !slices.Contains(strings.Split(out, "\n"), line) {
			pt.Errorf("Expected the line %q in\n%s", line, out)
		}
	}
}

const (
	unknownHint = `Those created by "unknown" are only deleted by name: arvm instance prune <name>`
	othersHint  = "arvm does not delete those of another server, copies, or those with an unknown mark. Use the tool of their backend."
)

func TestInstancePrune_All(t *testing.T) {
	pt := newPruneTest(t)
	out, err := pt.run("y\n")
	pt.want(err, "", nth(1))
	want := `BACKEND  NAME             CREATED           CREATED BY
a        arvm-l-11111111  2026-12-23 08:35  this server
a        arvm-l-22222222  2026-12-23 08:35  another arvm server
a        arvm-l-33333333  2026-12-23 08:35  unknown
a        arvm-l-44444444  2026-12-23 08:35  copy of arvm-l-11111111
a        web              2026-12-23 08:35  copy of arvm-l-11111111

` + unknownHint + "\n" + othersHint + `

Delete 1 instance that this server created? A job that still runs on it fails. [y/N] ` + "\nDeleted arvm-l-11111111\n"
	if out != want {
		t.Errorf("Expected\n%s\ngot\n%s", want, out)
	}

	pt = newPruneTest(t)
	pt.a.instances = pt.a.instances[1:]
	out, err = pt.run("y\n")
	pt.want(err, "")
	pt.wantText(out, unknownHint, othersHint)
	if strings.Contains(out, "[y/N]") {
		t.Errorf("Expected no question, got %s", out)
	}

	pt = newPruneTest(t)
	pt.a.instances = pt.a.instances[:1]
	out, err = pt.run("yes\n")
	pt.want(err, "", nth(1))
	if strings.Contains(out, unknownHint) || strings.Contains(out, othersHint) {
		t.Errorf("Expected no hint, got %s", out)
	}

	pt = newPruneTest(t)
	pt.a.instances = nil
	out, err = pt.run("y\n")
	pt.want(err, "")
	if out != "No leftover instances\n" {
		t.Errorf("Unexpected output %q", out)
	}
}

func TestInstancePrune_Names(t *testing.T) {
	const nothing = "nothing was deleted"
	for _, tt := range []struct {
		names   []string
		deleted []string
		lines   []string // Why some cannot be deleted
	}{
		{names: []string{nth(3)}, deleted: []string{nth(3)}},
		{names: []string{nth(1)}, deleted: []string{nth(1)}},
		{names: []string{nth(3), nth(3)}, deleted: []string{nth(3)}},
		{names: []string{nth(3), nth(1)}, deleted: []string{nth(3), nth(1)}},
		{names: []string{nth(2)}, lines: []string{"Cannot delete " + nth(2) + ": another arvm server created it"}},
		{names: []string{"web"}, lines: []string{"Cannot delete web: it is a copy of " + nth(1)}},
		{names: []string{nth(5)}, lines: []string{"Cannot delete " + nth(5) + ": its mark is unknown"}},
		{names: []string{nth(7)}, lines: []string{"Cannot delete " + nth(7) + ": it is not a leftover instance"}},
		{names: []string{"missing"}, lines: []string{"Cannot delete missing: it is not a leftover instance"}},
		{names: []string{nth(3), "web", nth(2)}, lines: []string{"Cannot delete web: it is a copy of " + nth(1), "Cannot delete " + nth(2) + ": another arvm server created it"}},
		{names: []string{nth(8)}, lines: []string{"Cannot delete " + nth(8) + ": it is on several backends: a, b"}},
	} {
		t.Run(strings.Join(tt.names, " "), func(t *testing.T) {
			pt := newPruneTest(t)
			later := pruned(nth(8), "")
			later.CreatedAt = later.CreatedAt.Add(time.Hour)
			b := &pruneBackend{instances: []types.ListedInstance{later}}
			pt.backends["b"] = b
			pt.a.instances = append(pt.a.instances, pruned(nth(5), "x"), pruned(nth(7), own(nth(7))), pruned(nth(8), ""))
			pt.addRunner(nth(7))

			out, err := pt.run("y\n", tt.names...)
			if len(tt.lines) == 0 {
				pt.want(err, "", tt.deleted...)
				return
			}
			pt.want(err, nothing)
			pt.wantText(out, tt.lines...)
			if len(b.deleted) > 0 || strings.Contains(out, "[y/N]") || strings.Count(out, "Cannot delete") != len(tt.lines) {
				t.Errorf("Expected only the reasons, got %s", out)
			}
		})
	}

	// The error that ends the command could not have so many names
	pt := newPruneTest(t)
	var names, lines []string
	for i := range 30 {
		name := fmt.Sprintf("%060d", i)
		names, lines = append(names, name), append(lines, "Cannot delete "+name+": it is not a leftover instance")
	}
	out, err := pt.run("y\n", names...)
	pt.want(err, nothing)
	pt.wantText(out, lines...)
}

func TestPruneQuestion(t *testing.T) {
	n1 := runner.Leftover{ListedInstance: pruned("n1", ""), Kind: runner.LeftoverOwn}
	n2 := runner.Leftover{ListedInstance: pruned("n2", ""), Kind: runner.LeftoverOwn}
	n3 := runner.Leftover{ListedInstance: pruned("n3", ""), Kind: runner.LeftoverUnknown}
	n8 := runner.Leftover{ListedInstance: pruned("n8", ""), Kind: runner.LeftoverUnknown}
	for _, tt := range []struct {
		chosen []runner.Leftover
		named  bool
		want   string
	}{
		{[]runner.Leftover{n1}, false, "Delete 1 instance that this server created? A job that still runs on it fails."},
		{[]runner.Leftover{n1, n2}, false, "Delete 2 instances that this server created? Jobs that still run on them fail."},
		{[]runner.Leftover{n1}, true, "Delete n1? A job that still runs on it fails."},
		{[]runner.Leftover{n1, n2}, true, "Delete n1, n2? Jobs that still run on them fail."},
		{[]runner.Leftover{n3}, true, "Delete n3? A job that still runs on it fails. It is not known who created n3. Another arvm server may use it."},
		{[]runner.Leftover{n1, n3}, true, "Delete n1, n3? Jobs that still run on them fail. It is not known who created n3. Another arvm server may use it."},
		{[]runner.Leftover{n3, n8}, true, "Delete n3, n8? Jobs that still run on them fail. It is not known who created n3, n8. Another arvm server may use them."},
	} {
		if got := pruneQuestion(tt.chosen, tt.named); got != tt.want {
			t.Errorf("Expected %q, got %q", tt.want, got)
		}
	}
}

func TestInstancePrune_ChecksAgain(t *testing.T) {
	failure := errors.New("no answer")
	for _, tt := range []struct {
		name     string
		instance string // nth(1) by default
		before   func(pt *pruneTest)
		listErrs []error
		deleted  bool
		lines    []string
		err      string
	}{
		{name: "no change", deleted: true, lines: []string{"Deleted " + nth(1)}},
		{name: "runner", before: func(pt *pruneTest) { pt.addRunner(nth(1)) }, lines: []string{"Kept " + nth(1) + ": a runner uses it now"}},
		{name: "mark", before: func(pt *pruneTest) { pt.a.instances[0].Mark = anotherServer + "/" + nth(1) }, lines: []string{"Kept " + nth(1) + ": it has changed"}},
		{name: "time", before: func(pt *pruneTest) { pt.a.instances[0].CreatedAt = time.Now() }, lines: []string{"Kept " + nth(1) + ": it has changed"}},
		{name: "server", before: func(pt *pruneTest) { pt.setServer(anotherServer, "host") }, lines: []string{"Kept " + nth(1) + ": the database has changed"}},
		{name: "runner of an unknown one", instance: nth(3), before: func(pt *pruneTest) { pt.addRunner(nth(3)) }, lines: []string{"Kept " + nth(3) + ": a runner uses it now"}},
		{name: "server of an unknown one", instance: nth(3), before: func(pt *pruneTest) { pt.setServer(anotherServer, "host") }, lines: []string{"Kept " + nth(3) + ": the database has changed"}},
		{name: "gone", before: func(pt *pruneTest) { pt.a.instances = nil }, lines: []string{"Deleted " + nth(1)}},
		{name: "list fails", before: func(pt *pruneTest) { pt.a.instances = nil }, listErrs: []error{nil, failure},
			lines: []string{"Failed to delete " + nth(1) + ": no answer"}, err: "failed to delete 1 instance"},
		{name: "list is not complete", listErrs: []error{nil, failure}, deleted: true,
			lines: []string{"Deleted " + nth(1), "Failed to search a: no answer"}, err: "failed to search 1 backend"},
		{name: "list is not complete, runner", before: func(pt *pruneTest) { pt.addRunner(nth(1)) }, listErrs: []error{nil, failure},
			lines: []string{"Kept " + nth(1) + ": a runner uses it now", "Failed to search a: no answer"}, err: "failed to search 1 backend"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pt := newPruneTest(t)
			pt.a.listErrs = tt.listErrs
			if tt.before != nil {
				pt.before = func() { tt.before(pt) }
			}
			name, args := nth(1), []string(nil)
			if tt.instance != "" {
				name, args = tt.instance, []string{tt.instance}
			}
			out, err := pt.run("y\n", args...)
			if tt.deleted {
				pt.want(err, tt.err, name)
			} else {
				pt.want(err, tt.err)
			}
			pt.wantText(out, tt.lines...)
		})
	}

	// Another process can use the database alone while the question is open
	pt := newPruneTest(t)
	pt.before = func() {
		for _, suffix := range databaseFileSuffixes {
			if err := os.Remove(pt.path + suffix); err != nil && !os.IsNotExist(err) {
				t.Error(err)
			}
		}
	}
	_, err := pt.run("y\n", nth(3))
	if err == nil || !strings.Contains(err.Error(), "failed to open "+pt.path) || len(pt.a.deleted) > 0 {
		t.Errorf("Expected an error and no deletion, got %v and %q", err, pt.a.deleted)
	}
	checkMissing(t, pt.path)
}

// Ctrl-C ends the command after the deletion that is going on.
func TestInstancePrune_Canceled(t *testing.T) {
	pt := newPruneTest(t)
	pt.a.instances = append(pt.a.instances, pruned(nth(9), own(nth(9))))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pt.a.onDelete = cancel
	var out strings.Builder
	p := instancePruner{
		prompt: prompt{in: strings.NewReader("y\n"), out: &out, terminal: true},
		path:   pt.path,
		failed: make(map[string]bool),
	}
	pt.want(p.run(ctx, &config.Config{}, nil), "canceled, 1 instance left", nth(1))
	if !strings.Contains(out.String(), "Deleted "+nth(1)) || strings.Contains(out.String(), "Deleted "+nth(9)) {
		t.Errorf("Expected one deletion, got %s", out.String())
	}
}

func TestInstancePrune_Question(t *testing.T) {
	const noTerminal = "nothing was deleted, since there is no terminal to confirm it: "
	for _, answer := range []string{"n\n", "\n", "yess\n", "y"} {
		pt := newPruneTest(t)
		out, err := pt.run(answer)
		pt.want(err, "")
		// The line break after the question is the one that was typed
		if !strings.HasSuffix(out, "Nothing was deleted\n") {
			t.Errorf("Expected that nothing was deleted, got %s", out)
		}
	}

	pt := newPruneTest(t)
	out, err := pt.run("")
	pt.want(err, noTerminal+"use --yes with the names of the instances to delete them without a question")
	if !strings.Contains(out, "this server") {
		t.Errorf("Expected a table, got %s", out)
	}
	_, err = pt.run("", nth(3))
	pt.want(err, noTerminal+"use --yes to delete without a question")

	pt = newPruneTest(t)
	_, err = pt.run("y\n", "--yes")
	pt.want(err, "--yes needs the names of the instances to delete")
	if pt.a.lists > 0 {
		t.Error("Expected that the backend is not asked")
	}

	out, err = pt.run("", "--yes", nth(3))
	pt.want(err, "", nth(3))
	pt.wantText(out, "Delete "+nth(3)+"? A job that still runs on it fails. It is not known who created "+nth(3)+". Another arvm server may use it.")
}

func TestInstancePrune_Database(t *testing.T) {
	pt := newPruneTest(t)
	dir := t.TempDir()
	config := pt.config
	pt.config = writeFile(t, strings.Replace(mustRead(t, config), pt.path, filepath.Join(dir, "state.db"), 1), t.TempDir(), "config.yaml")
	_, err := pt.run("y\n")
	if err == nil || !strings.Contains(err.Error(), "failed to open "+filepath.Join(dir, "state.db")) || pt.a.lists > 0 {
		t.Errorf("Expected an error about the database, got %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
		t.Errorf("Expected no files, got %v and %v", entries, err)
	}

	// Without an ID, nothing belongs to this server, and the command makes none
	pt.config = config
	pt.change(func(s *store.Store) error { return s.DeleteSetting(store.SettingServerID) })
	pt.a.instances = pt.a.instances[:1]
	out, err := pt.run("y\n")
	pt.want(err, "")
	if !strings.Contains(out, "another arvm server") {
		t.Errorf("Expected an instance of another server, got %s", out)
	}
	pt.change(func(s *store.Store) error {
		if _, found, err := s.GetSetting(store.SettingServerID); err != nil || found {
			t.Errorf("Expected no ID, got %t and %v", found, err)
		}
		return nil
	})
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInstancePrune_OtherHost(t *testing.T) {
	pt := newPruneTest(t)
	pt.setServer(thisServer, "other")
	pt.a.instances = pt.a.instances[:1]
	out, err := pt.run("y\n")
	pt.want(err, "")
	if !strings.Contains(out, "another arvm server") {
		t.Errorf("Expected an instance of another server, got %s", out)
	}
}

func TestInstancePrune_Duplicates(t *testing.T) {
	pt := newPruneTest(t)
	pt.a.instances = pt.a.instances[:1]
	b := &pruneBackend{instances: slices.Clone(pt.a.instances)}
	pt.backends["b"] = b
	out, err := pt.run("y\n")
	pt.want(err, "", nth(1))
	if len(b.deleted) > 0 || !strings.Contains(out, "Delete 1 instance ") {
		t.Errorf("Expected one deletion, got %q and %s", b.deleted, out)
	}
}

func TestInstancePrune_BackendErrors(t *testing.T) {
	failure := errors.New("no \x1b[2Janswer")
	const text = "no ?[2Janswer"

	pt := newPruneTest(t)
	pt.backends["0"] = &pruneBackend{listErrs: []error{failure}}
	out, err := pt.run("y\n")
	pt.want(err, "failed to search 1 backend", nth(1))
	pt.wantText(out, "Failed to search 0: "+text, "Deleted "+nth(1))

	pt = newPruneTest(t)
	pt.backends["0"] = &pruneBackend{listErrs: []error{failure}}
	out, err = pt.run("y\n", nth(7))
	pt.want(err, "nothing was deleted")
	pt.wantText(out, "Cannot delete "+nth(7)+": it was not found, and these backends could not be searched: 0")

	// It answers partly, both times
	pt = newPruneTest(t)
	pt.a.listErrs = []error{failure}
	out, err = pt.run("y\n")
	pt.want(err, "failed to search 1 backend", nth(1))
	if strings.Count(out, "Failed to search a: "+text) != 1 {
		t.Errorf("Expected the error once, got %s", out)
	}
	_, err = pt.run("n\n")
	pt.want(err, "failed to search 1 backend", nth(1))

	pt = newPruneTest(t)
	pt.a.instances = nil
	pt.a.listErrs = []error{failure}
	out, err = pt.run("y\n")
	pt.want(err, "failed to search 1 backend")
	if strings.Contains(out, "No leftover") {
		t.Errorf("Expected only the error, got %s", out)
	}

	pt = newPruneTest(t)
	pt.a.deleteErr = failure
	pt.backends["0"] = &pruneBackend{listErrs: []error{failure}}
	out, err = pt.run("y\n", nth(1), nth(3))
	pt.want(err, "failed to search 1 backend, failed to delete 2 instances", nth(1), nth(3))
	pt.wantText(out, "Failed to delete "+nth(1)+": "+text)

	pt = newPruneTest(t)
	pt.a.deleteErr, pt.a.getErr = failure, types.ErrInstanceNotFound
	out, err = pt.run("y\n")
	pt.want(err, "", nth(1))
	pt.wantText(out, "Deleted "+nth(1))
}

func TestInstancePrune_Text(t *testing.T) {
	pt := newPruneTest(t)
	pt.a.instances = []types.ListedInstance{pruned("web", thisServer+"/x\x1b[2J"), pruned("\x1b[1m", "x"), {ID: "m", Name: nth(3)}}
	out, err := pt.run("y\n")
	pt.want(err, "")
	if strings.Contains(out, "\x1b") || !strings.Contains(out, "?[1m") || strings.Count(out, "  unknown mark\n") != 2 || !strings.Contains(out, nth(3)+"  -  ") {
		t.Errorf("Expected text without control characters, got %q", out)
	}
}

// The real backends are made from the configuration, but not initialized.
func TestInstancePrune_ConfiguredBackends(t *testing.T) {
	pt := newPruneTest(t)
	instanceBackends = configuredBackends
	bin := t.TempDir()
	script := `#!/bin/sh
echo "$1" >>'` + bin + `/calls'
[ "$1" != ps ] || echo '{"id":"0a","names":"` + nth(1) + `","mark":"` + own(nth(1)) + `","created":"2026-12-23 14:05:06 +0530 IST"}'
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	out, err := pt.run("y\n")
	pt.want(err, "")
	pt.wantText(out, "Deleted "+nth(1))
	if calls := mustRead(t, filepath.Join(bin, "calls")); calls != "ps\nps\nrm\n" {
		t.Errorf("Expected two lists and a deletion, got %q", calls)
	}
}
