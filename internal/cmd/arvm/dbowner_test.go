package arvm

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

type chownCall struct {
	path     string
	uid, gid int
}

// fakeOwnership makes the commands run as the given effective UID. Paths in
// owners belong to that UID and GID, and every other path belongs to root, as
// if the command had created it. It returns the chown calls the commands make.
func fakeOwnership(t *testing.T, euid int, owners map[string][2]int, chownErr error) *[]chownCall {
	t.Helper()
	calls := &[]chownCall{}
	saved := databaseOwnership
	databaseOwnership = dbOwnership{
		geteuid: func() int { return euid },
		owner: func(path string, _ os.FileInfo) (int, int, bool) {
			o := owners[path]
			return o[0], o[1], true
		},
		lchown: func(path string, uid, gid int) error {
			*calls = append(*calls, chownCall{path, uid, gid})
			return chownErr
		},
		fchown: func(f *os.File, uid, gid int) error {
			*calls = append(*calls, chownCall{f.Name(), uid, gid})
			return chownErr
		},
	}
	t.Cleanup(func() { databaseOwnership = saved })
	return calls
}

func chownedPaths(calls []chownCall) []string {
	var paths []string
	for _, c := range calls {
		paths = append(paths, c.path)
	}
	return paths
}

func TestTokenCreate_NotRoot(t *testing.T) {
	dir := t.TempDir()
	calls := fakeOwnership(t, 1000, map[string][2]int{dir: {2000, 2000}}, nil)
	if _, err := createToken(t, filepath.Join(dir, "state.db"), "ci", []string{"read"}); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("Expected no ownership change when not root, got %v", *calls)
	}
}

func TestTokenCreate_RootInRootDirectory(t *testing.T) {
	calls := fakeOwnership(t, 0, nil, nil)
	if _, err := createToken(t, filepath.Join(t.TempDir(), "state.db"), "ci", []string{"read"}); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("Expected no ownership change in a directory owned by root, got %v", *calls)
	}
}

func TestTokenCreate_RootGivesNewDatabaseToDirectoryOwner(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	calls := fakeOwnership(t, 0, map[string][2]int{dir: {1000, 1001}}, nil)

	out, err := createToken(t, dbPath, "first", []string{"admin"})
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if !slices.Contains(*calls, chownCall{dbPath, 1000, 1001}) {
		t.Errorf("Expected %s to be given to 1000:1001, got %v", dbPath, *calls)
	}
	for _, c := range *calls {
		if !strings.HasPrefix(c.path, dbPath) || c.uid != 1000 || c.gid != 1001 {
			t.Errorf("Unexpected ownership change %v", c)
		}
	}

	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkToken(t, s, out, "first", "admin")
}

func TestTokenCreate_RootMissingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	calls := fakeOwnership(t, 0, nil, nil)

	_, err := createToken(t, filepath.Join(dir, "state.db"), "ci", []string{"read"})
	if err == nil || !strings.Contains(err.Error(), "does not exist") || !strings.Contains(err.Error(), "user that runs the server") {
		t.Errorf("Expected an error that says to create the directory, got %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Expected nothing to be created, got %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("Expected no ownership change, got %v", *calls)
	}
}

func TestTokenCreate_RootLeavesExistingFilesAlone(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	// A running server holds the database, its -wal and its -shm files.
	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// A -journal file that root left behind earlier.
	if err := os.WriteFile(dbPath+"-journal", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	calls := fakeOwnership(t, 0, map[string][2]int{
		dir:             {1000, 1000},
		dbPath:          {2000, 2000},
		dbPath + "-wal": {2000, 2000},
		dbPath + "-shm": {2000, 2000},
	}, nil)
	if _, err := createToken(t, dbPath, "ci", []string{"read"}); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("Expected files that existed before to be left alone, got %v", *calls)
	}
}

func TestTokenCreate_RootFailurePartway(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	calls := fakeOwnership(t, 0, map[string][2]int{dir: {1000, 1000}}, nil)

	if _, err := createToken(t, dbPath, "ci", []string{"root"}); !errors.Is(err, store.ErrInvalidScopes) {
		t.Errorf("Expected ErrInvalidScopes, got %v", err)
	}
	if !slices.Contains(*calls, chownCall{dbPath, 1000, 1000}) {
		t.Errorf("Expected the database to be given to 1000 after a failure, got %v", *calls)
	}
}

func TestTokenCreate_RootChownFails(t *testing.T) {
	dir := t.TempDir()
	chownErr := errors.New("operation not permitted")
	fakeOwnership(t, 0, map[string][2]int{dir: {1000, 1000}}, chownErr)

	if _, err := createToken(t, filepath.Join(dir, "state.db"), "ci", []string{"root"}); !errors.Is(err, store.ErrInvalidScopes) || !errors.Is(err, chownErr) {
		t.Errorf("Expected both errors, got %v", err)
	}
	if _, err := createToken(t, filepath.Join(t.TempDir(), "state.db"), "ci", []string{"read"}); err != nil {
		t.Fatal(err)
	}
	if _, err := createToken(t, filepath.Join(dir, "other.db"), "ci", []string{"read"}); !errors.Is(err, chownErr) {
		t.Errorf("Expected the chown error, got %v", err)
	}
}

func TestDatabaseFiles_SkipsSymlinksAndDirectories(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	calls := fakeOwnership(t, 0, map[string][2]int{dir: {1000, 1000}}, nil)

	files, err := databaseOwnership.prepare(dbPath)
	if err != nil || files == nil {
		t.Fatalf("Expected files to watch, got %v, %v", files, err)
	}
	// Created while the database was open.
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dbPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dbPath+"-wal", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath+"-shm", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := files.finish(); err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if got := chownedPaths(*calls); !slices.Equal(got, []string{dbPath + "-shm"}) {
		t.Errorf("Expected only the regular file to change owner, got %v", got)
	}
}

func TestDatabaseFiles_LeavesFilesOfOthers(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	// The server created this file while the command ran.
	calls := fakeOwnership(t, 0, map[string][2]int{dir: {1000, 1000}, dbPath + "-wal": {1000, 1000}}, nil)

	files, err := databaseOwnership.prepare(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath+"-wal", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := files.finish(); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 0 {
		t.Errorf("Expected no ownership change, got %v", *calls)
	}
}

func TestDatabaseFiles_DirectoryIsAFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fakeOwnership(t, 0, nil, nil)
	if _, err := databaseOwnership.prepare(filepath.Join(file, "state.db")); err == nil {
		t.Error("Expected an error when the database is not in a directory")
	}
}

func TestTokenList_Root(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "state.db")
	s, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	calls := fakeOwnership(t, 0, map[string][2]int{dir: {1000, 1000}, dbPath: {1000, 1000}}, nil)
	if out, err := listTokens(t, dbPath); err != nil || out != "[]\n" {
		t.Errorf("Expected [], got %q, %v", out, err)
	}
	for _, c := range *calls {
		if c.path != dbPath+"-wal" && c.path != dbPath+"-shm" {
			t.Errorf("Unexpected ownership change %v", c)
		}
	}

	if _, err := listTokens(t, filepath.Join(t.TempDir(), "missing", "state.db")); err == nil {
		t.Error("Expected an error without a database")
	}
}

func TestFileOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if uid, _, ok := fileOwner(path, fi); !ok || uid != os.Getuid() {
		t.Errorf("Expected owner %d, got %d, %v", os.Getuid(), uid, ok)
	}
}
