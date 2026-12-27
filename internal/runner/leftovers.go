package runner

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/naming"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// LeftoverKind says who created a leftover, as far as its mark tells.
type LeftoverKind int

const (
	// LeftoverOwn is an instance of this server. Only these are deleted without a name.
	LeftoverOwn LeftoverKind = iota
	// LeftoverOther is an instance of another server, or of an earlier database.
	LeftoverOther
	// LeftoverCopy has the mark of another instance, of any server.
	LeftoverCopy
	// LeftoverUnknown has the name of a runner, but no mark.
	LeftoverUnknown
	// LeftoverBadMark has a mark that arvm does not make.
	LeftoverBadMark
)

// Leftover is an instance that no runner in the database has.
type Leftover struct {
	types.ListedInstance
	Backend string
	Kind    LeftoverKind
	CopyOf  string // Name in the mark, for LeftoverCopy
}

// LeftoverStore is the part of store.Store that tells which instances have a runner.
type LeftoverStore interface {
	ListRunners(pool, state string) ([]*store.Runner, error)
}

// Tests shorten them
var (
	leftoverListTimeout   = 30 * time.Second // Each List, also the second one
	leftoverDeleteTimeout = 5 * time.Minute  // Only the deletion
)

// FindLeftovers returns the leftovers on the backends, sorted by backend and name, and
// the errors of backends by name. A backend can have both. err is only set if the store
// fails. A server can use the store at the same time.
func FindLeftovers(ctx context.Context, s LeftoverStore, backends map[string]types.Backend, serverID string) (found []Leftover, failed map[string]error, err error) {
	// A runner is stored before its instance is created, and deleted after it. So an
	// instance in the lists has its runner in one of the two readings
	used := make(map[string]bool)
	if err := addInstances(s, used); err != nil {
		return nil, nil, err
	}

	lists := make(map[string][]types.ListedInstance)
	failed = make(map[string]error)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for name, b := range backends {
		wg.Go(func() {
			instances, err := listInstances(ctx, b)
			mu.Lock()
			defer mu.Unlock()
			lists[name] = instances
			if err != nil {
				failed[name] = err
			}
		})
	}
	wg.Wait()

	if err := addInstances(s, used); err != nil {
		return nil, nil, err
	}

	// Two backends can use the same server. The times are no part of the key as they are,
	// since equal ones can differ in their zone
	type identity struct {
		name, mark string
		created    int64
	}
	seen := make(map[identity]bool)
	for _, backend := range slices.Sorted(maps.Keys(lists)) {
		instances := lists[backend]
		slices.SortFunc(instances, func(a, b types.ListedInstance) int { return strings.Compare(a.Name, b.Name) })
		for _, i := range instances {
			kind, copyOf, ok := leftoverKind(i, serverID)
			id := identity{i.Name, i.Mark, i.CreatedAt.UnixNano()}
			if !ok || used[i.Name] || used[i.ID] || seen[id] {
				continue
			}
			seen[id] = true
			found = append(found, Leftover{ListedInstance: i, Backend: backend, Kind: kind, CopyOf: copyOf})
		}
	}
	return found, failed, nil
}

// addInstances adds the names of all runners and of their instances. They count for every
// backend.
func addInstances(s LeftoverStore, used map[string]bool) error {
	runners, err := s.ListRunners("", "")
	if err != nil {
		return err
	}
	for _, r := range runners {
		used[r.Name] = true
		if r.InstanceID.String != "" {
			used[r.InstanceID.String] = true
		}
	}
	return nil
}

func listInstances(ctx context.Context, b types.Backend) ([]types.ListedInstance, error) {
	ctx, cancel := context.WithTimeout(ctx, leftoverListTimeout)
	defer cancel()
	return b.List(ctx)
}

// leftoverKind returns the kind of an instance without a runner, and which one it is a copy
// of. ok is false if the instance has nothing to do with arvm, or is a base.
func leftoverKind(i types.ListedInstance, serverID string) (kind LeftoverKind, copyOf string, ok bool) {
	if strings.HasPrefix(i.Name, types.BasePrefix) || strings.HasPrefix(i.Name, types.BuildPrefix) {
		return 0, "", false
	}
	runnerName := naming.RunnerIDPrefix(i.Name) != ""
	if i.Mark == "" {
		return LeftoverUnknown, "", runnerName
	}
	server, name, valid := naming.ParseMark(i.Mark)
	switch {
	case !valid:
		return LeftoverBadMark, "", true
	case name != i.Name:
		return LeftoverCopy, name, true
	case server != serverID:
		return LeftoverOther, "", true
	case !runnerName:
		// arvm gives no instance such a name
		return LeftoverBadMark, "", true
	}
	return LeftoverOwn, "", true
}

// Deletion is what DeleteLeftover did.
type Deletion struct {
	Kept    string // Why the instance was kept, empty if it was deleted
	ListErr error  // The backend answered only partly, but had the instance in its answer
}

// DeleteLeftover checks a leftover again and deletes it. An instance that is gone counts as
// deleted. serverID returns the present ID in the database, which must be the given one:
// the runners of another database say nothing about the instance. With an error, the
// instance is not known to be deleted.
func DeleteLeftover(ctx context.Context, s LeftoverStore, b types.Backend, l Leftover, id string, serverID func() (string, error)) (Deletion, error) {
	instances, listErr := listInstances(ctx, b)
	i := slices.IndexFunc(instances, func(i types.ListedInstance) bool { return i.ID == l.ID })
	if i < 0 {
		return Deletion{}, listErr
	}
	d := Deletion{ListErr: listErr}
	if now := instances[i]; now.Name != l.Name || now.Mark != l.Mark || !now.CreatedAt.Equal(l.CreatedAt) {
		d.Kept = "it has changed"
		return d, nil
	}

	// The database comes last, since a runner is stored before its instance is created
	current, err := serverID()
	if err != nil {
		return d, err
	}
	if current != id {
		d.Kept = "the database has changed"
		return d, nil
	}
	used := make(map[string]bool)
	if err := addInstances(s, used); err != nil {
		return d, err
	}
	if used[l.Name] || used[l.ID] {
		d.Kept = "a runner uses it now"
		return d, nil
	}

	ctx, cancel := context.WithTimeout(ctx, leftoverDeleteTimeout)
	defer cancel()
	return d, deleteExisting(ctx, b, l.ID)
}
