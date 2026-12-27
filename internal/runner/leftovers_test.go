package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	leftoverServer = "aaaaaaaaaaaaaaaa"
	otherServer    = "bbbbbbbbbbbbbbbb"
	leftoverTime   = "2026-12-23T14:05:06+05:30"
)

// leftoverBackend has instances, some without a time.
type leftoverBackend struct {
	types.Backend
	instances []types.ListedInstance
	listErr   error
	deleteErr error
	getErr    error
	onList    func() // Runs after the list was made
	hangList  bool
	hang      bool // Whether deletions hang
	deleted   []string
}

func (b *leftoverBackend) List(ctx context.Context) ([]types.ListedInstance, error) {
	if b.hangList {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	list := slices.Clone(b.instances)
	for i := range list {
		if !list[i].CreatedAt.IsZero() {
			// Each answer of a backend is parsed again, so that equal times have different zones
			list[i].CreatedAt = parsedAgain(list[i].CreatedAt)
		}
	}
	if b.onList != nil {
		b.onList()
	}
	return list, b.listErr
}

func parsedAgain(at time.Time) time.Time {
	at, err := time.Parse(time.RFC3339Nano, at.Format(time.RFC3339Nano))
	if err != nil {
		panic(err)
	}
	return at
}

func (b *leftoverBackend) Get(context.Context, string) (*types.Instance, error) {
	return &types.Instance{}, b.getErr
}

func (b *leftoverBackend) Delete(ctx context.Context, id string, force bool) error {
	if !force {
		return errors.New("not forced")
	}
	b.deleted = append(b.deleted, id)
	if b.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return b.deleteErr
}

func numbered(n int) string { return fmt.Sprintf("arvm-l-%08d", n*11111111) }

func listed(name, mark string) types.ListedInstance {
	at, err := time.Parse(time.RFC3339, leftoverTime)
	if err != nil {
		panic(err)
	}
	return types.ListedInstance{ID: "id-" + name, Name: name, Mark: mark, CreatedAt: at}
}

func ownInstance(n int) types.ListedInstance {
	return listed(numbered(n), leftoverServer+"/"+numbered(n))
}

func leftoverStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func addRecord(t *testing.T, s *store.Store, name, backend, instance string, state State) {
	t.Helper()
	r := &store.Runner{ID: "x" + name, Name: name, PoolID: "p", BackendType: backend, State: string(state)}
	if err := s.CreateRunner(r); err != nil {
		t.Fatal(err)
	}
	r.InstanceID = sql.NullString{String: instance, Valid: instance != ""}
	if err := s.UpdateRunner(r); err != nil {
		t.Fatal(err)
	}
}

// findNames returns the leftovers as "backend name kind copyOf".
func findNames(t *testing.T, s LeftoverStore, backends map[string]types.Backend) ([]string, map[string]error) {
	t.Helper()
	found, failed, err := FindLeftovers(t.Context(), s, backends, leftoverServer)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[LeftoverKind]string{LeftoverOwn: "own", LeftoverOther: "other", LeftoverCopy: "copy", LeftoverUnknown: "unknown", LeftoverBadMark: "bad"}
	var names []string
	for _, l := range found {
		name := l.Backend + " " + l.Name + " " + kinds[l.Kind]
		if l.CopyOf != "" {
			name += " " + l.CopyOf
		}
		names = append(names, name)
	}
	return names, failed
}

func wantFound(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("Expected %q, got %q", want, got)
	}
}

func TestFindLeftovers_Listed(t *testing.T) {
	s := leftoverStore(t)
	addRecord(t, s, numbered(1), "a", "", StateProvisioning)
	addRecord(t, s, "another", "a", numbered(2), StateIdle)
	addRecord(t, s, numbered(3), "b", numbered(3), StateKept)
	addRecord(t, s, "renamed", "a", "id-"+numbered(5), StateBusy)
	b := &leftoverBackend{instances: []types.ListedInstance{
		ownInstance(1), ownInstance(2), ownInstance(3), ownInstance(4), ownInstance(5),
		listed("web", ""), listed("arvm-notes", ""), listed("arvm-l-1111111g", ""),
		listed("arvm.base.0123456789ab.202612250000", ""),
		listed("arvm.build.0123456789ab.202612250000", otherServer+"/x"),
	}}
	got, _ := findNames(t, s, map[string]types.Backend{"a": b})
	wantFound(t, got, "a "+numbered(4)+" own")
}

func TestFindLeftovers_Kinds(t *testing.T) {
	s := leftoverStore(t)
	b := &leftoverBackend{instances: []types.ListedInstance{
		ownInstance(1),
		listed(numbered(2), otherServer+"/"+numbered(2)),
		listed(numbered(3), ""),
		listed("web", leftoverServer+"/"+numbered(1)),
		listed(numbered(4), leftoverServer+"/"+numbered(1)),
		listed(numbered(5), "x"),
		listed("web2", leftoverServer+"/web2"),
		listed(numbered(6), "/"+numbered(6)),
		listed("web3", leftoverServer+"/x          a  "+numbered(2)+"  this server"),
	}}
	got, _ := findNames(t, s, map[string]types.Backend{"a": b})
	wantFound(t, got,
		"a "+numbered(1)+" own",
		"a "+numbered(2)+" other",
		"a "+numbered(3)+" unknown",
		"a "+numbered(4)+" copy "+numbered(1),
		"a "+numbered(5)+" bad",
		"a "+numbered(6)+" bad",
		"a web copy "+numbered(1),
		"a web2 bad",
		"a web3 bad",
	)

	// Without an ID, nothing belongs to this server
	found, _, err := FindLeftovers(t.Context(), s, map[string]types.Backend{"a": &leftoverBackend{instances: []types.ListedInstance{ownInstance(1)}}}, "")
	if err != nil || len(found) != 1 || found[0].Kind != LeftoverOther {
		t.Errorf("Expected an instance of another server, got %+v and %v", found, err)
	}

	// A copy with the same name is hidden while the original has a record
	addRecord(t, s, numbered(9), "a", "", StateIdle)
	onB := map[string]types.Backend{"a": &leftoverBackend{}, "b": &leftoverBackend{instances: []types.ListedInstance{ownInstance(9)}}}
	got, _ = findNames(t, s, onB)
	wantFound(t, got)
	if err := s.DeleteRunner("x" + numbered(9)); err != nil {
		t.Fatal(err)
	}
	got, _ = findNames(t, s, onB)
	wantFound(t, got, "b "+numbered(9)+" own")
}

func TestFindLeftovers_Races(t *testing.T) {
	s := leftoverStore(t)
	addRecord(t, s, numbered(2), "a", numbered(2), StateIdle)
	b := &leftoverBackend{
		instances: []types.ListedInstance{ownInstance(1), ownInstance(2), ownInstance(3)},
		onList: func() {
			addRecord(t, s, numbered(1), "a", "", StateProvisioning)
			if err := s.DeleteRunner("x" + numbered(2)); err != nil {
				t.Error(err)
			}
		},
	}
	got, _ := findNames(t, s, map[string]types.Backend{"a": b})
	wantFound(t, got, "a "+numbered(3)+" own")
}

func TestFindLeftovers_Duplicates(t *testing.T) {
	s := leftoverStore(t)
	a, b := &leftoverBackend{instances: []types.ListedInstance{ownInstance(1)}}, &leftoverBackend{instances: []types.ListedInstance{ownInstance(1)}}
	backends := map[string]types.Backend{"b": b, "a": a}
	got, _ := findNames(t, s, backends)
	wantFound(t, got, "a "+numbered(1)+" own")

	b.instances[0].CreatedAt = b.instances[0].CreatedAt.Add(time.Second)
	got, _ = findNames(t, s, backends)
	wantFound(t, got, "a "+numbered(1)+" own", "b "+numbered(1)+" own")
}

func shortenLeftoverLimits(t *testing.T) {
	list, deletion := leftoverListTimeout, leftoverDeleteTimeout
	leftoverListTimeout, leftoverDeleteTimeout = 50*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { leftoverListTimeout, leftoverDeleteTimeout = list, deletion })
}

func TestFindLeftovers_Limit(t *testing.T) {
	shortenLeftoverLimits(t)
	partly := errors.New("partly")
	got, failed := findNames(t, leftoverStore(t), map[string]types.Backend{
		"a": &leftoverBackend{hangList: true},
		"b": &leftoverBackend{instances: []types.ListedInstance{ownInstance(1)}},
		"c": &leftoverBackend{instances: []types.ListedInstance{ownInstance(2)}, listErr: partly},
	})
	wantFound(t, got, "b "+numbered(1)+" own", "c "+numbered(2)+" own")
	if names := slices.Sorted(maps.Keys(failed)); !slices.Equal(names, []string{"a", "c"}) ||
		!errors.Is(failed["a"], context.DeadlineExceeded) || !errors.Is(failed["c"], partly) {
		t.Errorf("Unexpected errors: %v", failed)
	}
}

func TestFindLeftovers_StoreError(t *testing.T) {
	s := leftoverStore(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if found, _, err := FindLeftovers(t.Context(), s, map[string]types.Backend{"a": &leftoverBackend{instances: []types.ListedInstance{ownInstance(1)}}}, leftoverServer); err == nil {
		t.Errorf("Expected an error, got %+v", found)
	}
}

func TestDeleteLeftover(t *testing.T) {
	failure := errors.New("failed")
	for _, tt := range []struct {
		name    string
		change  func(t *testing.T, s *store.Store, b *leftoverBackend)
		id      string // In the database, leftoverServer by default
		idErr   error
		deleted bool // Whether Delete was called
		kept    string
		listErr error
		err     error
	}{
		{name: "no change", deleted: true},
		{name: "runner with the name", kept: "a runner uses it now", change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			addRecord(t, s, numbered(1), "other", "", StateProvisioning)
		}},
		{name: "runner with the instance", kept: "a runner uses it now", change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			addRecord(t, s, "another", "a", numbered(1), StateIdle)
		}},
		{name: "runner with the instance ID", kept: "a runner uses it now", change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			addRecord(t, s, "another", "a", "id-"+numbered(1), StateIdle)
		}},
		{name: "runner that appears after the list", kept: "a runner uses it now", change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			b.onList = func() { addRecord(t, s, numbered(1), "a", "", StateProvisioning) }
		}},
		{name: "other name", kept: "it has changed", change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			b.instances[0].Name = numbered(2)
		}},
		{name: "other mark", kept: "it has changed", change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			b.instances[0].Mark = otherServer + "/" + numbered(1)
		}},
		{name: "other time", kept: "it has changed", change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			b.instances[0].CreatedAt = b.instances[0].CreatedAt.Add(time.Second)
		}},
		{name: "other server ID", id: otherServer, kept: "the database has changed"},
		{name: "server ID fails", idErr: failure, err: failure},
		{name: "store fails", err: sql.ErrConnDone, change: func(t *testing.T, s *store.Store, b *leftoverBackend) { _ = s.Close() }},
		{name: "gone", change: func(t *testing.T, s *store.Store, b *leftoverBackend) { b.instances = nil }},
		{name: "other ID", change: func(t *testing.T, s *store.Store, b *leftoverBackend) { b.instances[0].ID = "new" }},
		{name: "list fails", err: failure, change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			b.instances, b.listErr = nil, failure
		}},
		{name: "list is not complete", deleted: true, listErr: failure, change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			b.listErr = failure
		}},
		{name: "list is not complete, runner", kept: "a runner uses it now", listErr: failure, change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			b.listErr = failure
			addRecord(t, s, numbered(1), "a", "", StateProvisioning)
		}},
		{name: "deletion fails", deleted: true, err: failure, change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			b.deleteErr = failure
		}},
		{name: "gone before the deletion", deleted: true, change: func(t *testing.T, s *store.Store, b *leftoverBackend) {
			b.deleteErr, b.getErr = failure, types.ErrInstanceNotFound
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := leftoverStore(t)
			b := &leftoverBackend{instances: []types.ListedInstance{ownInstance(1)}}
			found, _, err := FindLeftovers(t.Context(), s, map[string]types.Backend{"a": b}, leftoverServer)
			if err != nil || len(found) != 1 {
				t.Fatalf("Expected a leftover, got %+v and %v", found, err)
			}
			if tt.change != nil {
				tt.change(t, s, b)
			}
			id := leftoverServer
			if tt.id != "" {
				id = tt.id
			}

			got, err := DeleteLeftover(t.Context(), s, b, found[0], leftoverServer, func() (string, error) { return id, tt.idErr })
			if (err != nil) != (tt.err != nil) || tt.err == failure && !errors.Is(err, failure) {
				t.Errorf("Expected the error %v, got %v", tt.err, err)
			}
			if got.Kept != tt.kept || !errors.Is(got.ListErr, tt.listErr) {
				t.Errorf("Expected %q and %v, got %+v", tt.kept, tt.listErr, got)
			}
			var want []string
			if tt.deleted {
				want = []string{"id-" + numbered(1)}
			}
			if !slices.Equal(b.deleted, want) {
				t.Errorf("Expected deletions of %q, got %q", want, b.deleted)
			}
		})
	}
}

func TestDeleteLeftover_Limits(t *testing.T) {
	shortenLeftoverLimits(t)
	s := leftoverStore(t)
	same := func() (string, error) { return leftoverServer, nil }
	l := Leftover{ListedInstance: ownInstance(1), Backend: "a"}

	b := &leftoverBackend{hangList: true}
	if _, err := DeleteLeftover(t.Context(), s, b, l, leftoverServer, same); !errors.Is(err, context.DeadlineExceeded) || len(b.deleted) != 0 {
		t.Errorf("Expected no deletion after the limit of the list, got %v and %q", err, b.deleted)
	}
	b = &leftoverBackend{instances: []types.ListedInstance{ownInstance(1)}, hang: true}
	if _, err := DeleteLeftover(t.Context(), s, b, l, leftoverServer, same); !errors.Is(err, context.DeadlineExceeded) || len(b.deleted) != 1 {
		t.Errorf("Expected the limit to end the deletion, got %v and %q", err, b.deleted)
	}
}
