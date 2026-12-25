package doctor

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

func TestFiles_UserDefault(t *testing.T) {
	s := newSetup(t)
	o := s.run()
	o.only()
	o.expect(OK, "data directory", ".local/share/arvm, which arvm creates")
	o.expect(OK, "database", "state.db, which arvm creates")
	if _, err := os.Stat(filepath.Join(s.home, ".local")); !os.IsNotExist(err) {
		t.Errorf("Expected nothing to be created, got %v", err)
	}
}

func TestFiles_HomeNotWritable(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	s.run()
	s.chmod(s.home, 0o500)
	o := s.check()
	o.expect(Problem, "data directory", "may not create it in "+s.home, "sudo install -d -m 700 -o ")
	o.expect(Skipped, "database")
	o.only("data directory", "database")
}

func TestFiles_LinkToNothing(t *testing.T) {
	s := newSetup(t)
	s.write(filepath.Join(s.home, ".local/share/x"), "", 0o600)
	if err := os.Symlink("missing", filepath.Join(s.home, ".local/share/arvm")); err != nil {
		t.Fatal(err)
	}
	s.run().expect(Problem, "data directory", "is a link to something that does not exist")
}

func TestFiles_DataDirInFile(t *testing.T) {
	s := newSetup(t)
	dir := filepath.Join(s.home, "data dir")
	s.global = "global: {data_dir: '" + dir + "'}\n"
	o := s.run()
	o.expect(Problem, "data directory", dir+" does not exist", "'"+dir+"'")
	o.expect(Skipped, "database")
	o.expect(OK, "disk")

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s.check().only()

	if os.Geteuid() != 0 {
		s.chmod(dir, 0o500)
		s.check().expect(Problem, "data directory", "may not write to "+dir, "Run: chmod u+rwx '"+dir+"'")
	}
}

// outside moves the configuration out of the user's config directory, so that
// data_dir defaults to /var/lib/arvm.
func (s *setup) outside() {
	s.t.Helper()
	if _, err := os.Stat("/var/lib/arvm"); err == nil {
		s.t.Skip("this machine has a /var/lib/arvm")
	}
	s.config = filepath.Join(s.home, "config.yaml")
}

func TestFiles_SystemDefault(t *testing.T) {
	s := newSetup(t)
	s.outside()
	s.run().expect(Problem, "data directory", "/var/lib/arvm does not exist")
}

func TestFiles_DatabaseElsewhere(t *testing.T) {
	s := newSetup(t)
	s.outside()
	dir := filepath.Join(s.home, "db")
	s.rest += "database: {path: " + filepath.Join(dir, "state.db") + "}\n"
	var asked []string
	s.opts.Free = func(dir string) (uint64, error) {
		asked = append(asked, dir)
		return 9e9, nil
	}
	s.run().expect(Problem, "database", dir+" does not exist")

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	asked = nil
	o := s.check()
	o.only("disk")
	o.expect(Warning, "disk", "only 9.0 GB free in "+dir)
	if len(o.find("data directory")) != 0 || len(asked) != 1 || asked[0] != dir {
		t.Errorf("Expected only %s to be checked, got %v and:\n%s", dir, asked, o.text)
	}
}

func TestFiles_DatabaseLinkAndMemory(t *testing.T) {
	s := newSetup(t)
	target := filepath.Join(s.home, "real")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(s.home, "link.db")
	if err := os.Symlink("real/state.db", link); err != nil {
		t.Fatal(err)
	}
	rest := s.rest
	s.rest = rest + "database: {path: '" + link + "?x=y'}\n"
	s.run().expect(OK, "database", filepath.Join(target, "state.db"))
	s.rest = rest + "database: {path: ':memory:'}\n"
	o := s.run()
	o.only()
	o.expect(OK, "database", "only in memory")
}

func TestDatabaseFile(t *testing.T) {
	loop := filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/a/b.db":               "/a/b.db",
		"/a/b.db?_pragma=x":     "/a/b.db",
		"file:/a/b%20c.db?x=y":  "/a/b c.db",
		"file:///a/b.db":        "/a/b.db",
		":memory:":              "",
		"file::memory:?cache=x": "",
	} {
		if got, err := databaseFile(path); got != want || err != nil {
			t.Errorf("Expected %q for %s, got %q, %v", want, path, got, err)
		}
	}
	if _, err := databaseFile(loop); err == nil {
		t.Error("Expected an error for a link to itself")
	}
}

// database creates a data directory with a database, which belongs to the runners
// of a GitHub server. The returned store is still open.
func (s *setup) database(server string, runners int) (*store.Store, string) {
	s.t.Helper()
	dir := filepath.Join(s.home, ".local/share/arvm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.t.Fatal(err)
	}
	db, err := store.NewLocked(filepath.Join(dir, "state.db"), logging.New("error"))
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = db.Close() })
	if err := db.SetSetting(store.SettingGitHubServer, server); err != nil {
		s.t.Fatal(err)
	}
	for i := range runners {
		id := string(rune('a' + i))
		if err := db.CreateRunner(&store.Runner{ID: id, Name: id, PoolID: "p1", BackendType: "docker", State: "idle"}); err != nil {
			s.t.Fatal(err)
		}
	}
	return db, dir
}

func (s *setup) server() string { return strings.TrimPrefix(s.github.URL, "http://") }

// One command corrects all files.
func TestDatabase_SeveralFiles(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	db, dir := s.database(s.server(), 0)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	file := s.write(filepath.Join(dir, "state.db"), "", 0o400)
	s.write(file+"-shm", "", 0o400)
	if got, want := s.run().expect(Problem, "database").fix, "Run: chmod u+rw "+file+" "+file+"-shm"; got != want {
		t.Errorf("Expected %s, got %s", want, got)
	}
}

// The files of a database are the same after the checks, whether a server runs,
// was stopped or was killed.
func TestDatabase_Server(t *testing.T) {
	for _, tt := range []struct {
		name    string
		server  string
		runners int
		want    Status
	}{
		{"same server", "", 2, OK},
		{"another server without runners", "old.example.com", 0, OK},
		{"another server with runners", "old.example.com", 2, Problem},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSetup(t)
			server := tt.server
			if server == "" {
				server = s.server()
			}
			db, dir := s.database(server, tt.runners)
			s.run()

			check := func(state string) {
				t.Helper()
				before := snapshot(t, s.home)
				o := s.check()
				expectSame(t, before, snapshot(t, s.home))
				if tt.want == OK {
					o.expect(OK, "database", "state.db")
					o.only()
				} else {
					o.expect(Problem, "database", "2 runners still belong to old.example.com", "#changing-the-server")
					o.only("database")
				}
				if t.Failed() {
					t.Fatalf("The checks failed while the server was %s", state)
				}
			}
			check("running")

			killed := map[string][]byte{}
			for _, suffix := range []string{"", "-wal", "-shm"} {
				data, err := os.ReadFile(filepath.Join(dir, "state.db"+suffix))
				if err != nil {
					t.Fatal(err)
				}
				killed[suffix] = data
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			check("stopped")

			for suffix, data := range killed {
				s.write(filepath.Join(dir, "state.db"+suffix), string(data), 0o600)
			}
			check("killed")
		})
	}
}

func TestDatabase_Files(t *testing.T) {
	notRoot(t)
	for _, suffix := range []string{"", "-wal", "-shm", "-journal", ".lock"} {
		t.Run("state.db"+suffix, func(t *testing.T) {
			s := newSetup(t)
			db, dir := s.database(s.server(), 0)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			mode := os.FileMode(0o400)
			if suffix == ".lock" {
				mode = 0 // It is only read
			}
			path := s.write(filepath.Join(dir, "state.db"+suffix), "", mode)
			o := s.run()
			o.expect(Problem, "database", path, "chmod")
			o.only("database")
		})
	}
}

// A command is not cut off like other text.
func TestDatabase_LongPath(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	dir := filepath.Join(s.home, strings.Repeat("a", 200), strings.Repeat("b", 200), strings.Repeat("c", 200))
	file := s.write(filepath.Join(dir, "state.db"), "", 0o400)
	s.rest += "database: {path: " + file + "}\n"
	if got := s.run().expect(Problem, "database").fix; !strings.HasSuffix(got, "chmod u+rw "+file) {
		t.Errorf("Expected the whole command, got %s", got)
	}
}

func TestDatabase_OtherContents(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(t *testing.T, s *setup, file string)
		want   Status
		parts  []string
	}{
		{"empty", func(t *testing.T, s *setup, file string) { s.write(file, "", 0o600) }, OK, nil},
		{"text", func(t *testing.T, s *setup, file string) { s.write(file, "hello, this is no database", 0o600) }, Problem, []string{"not a database"}},
		{"directory", func(t *testing.T, s *setup, file string) {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(file, 0o700); err != nil {
				t.Fatal(err)
			}
		}, Problem, []string{"not a regular file"}},
		{"lock is a link", func(t *testing.T, s *setup, file string) {
			if err := os.Remove(file + ".lock"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/dev/null", file+".lock"); err != nil {
				t.Fatal(err)
			}
		}, Problem, []string{"state.db.lock is not a regular file"}},
		{"older version", func(t *testing.T, s *setup, file string) {
			db, err := sql.Open("sqlite", file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("DROP TABLE settings"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}, Skipped, []string{"cannot tell whether github.api_url still fits", "the next start updates the database"}},
		{"invalid last job of an earlier server", func(t *testing.T, s *setup, file string) {
			db, err := store.New(file)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.SetSetting("github_server_last_old_job", "x"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}, Problem, []string{"invalid last job of the earlier GitHub server", "replace the file by a copy"}},
		{"another journal mode", func(t *testing.T, s *setup, file string) {
			db, err := sql.Open("sqlite", file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("PRAGMA journal_mode = DELETE"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}, OK, nil},
		{"interrupted change", func(t *testing.T, s *setup, file string) { s.write(file+"-journal", "x", 0o600) }, Skipped, []string{"interrupted"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSetup(t)
			db, dir := s.database(s.server(), 0)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			tt.change(t, s, filepath.Join(dir, "state.db"))
			s.run()
			before := snapshot(t, s.home)
			o := s.check()
			expectSame(t, before, snapshot(t, s.home))
			o.expect(tt.want, "database", tt.parts...)
			o.only("database")
		})
	}
}

// Root can use every file, so its checks say little about the server's user.
func TestFiles_Root(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	dir := filepath.Join(s.home, ".local/share/arvm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s.opts.Euid = func() int { return 0 }
	me := userName(os.Geteuid())
	o := s.run()
	o.expect(Warning, "data directory", "belongs to "+me, "runs as root", "sudo -H -u "+me+" /opt/arvm doctor --config ")
	o.only("data directory")
}

func TestDisk(t *testing.T) {
	for free, want := range map[uint64]Status{11e9: OK, 9e9: Warning, 5e6: Problem, 0: Problem} {
		s := newSetup(t)
		s.opts.Free = func(string) (uint64, error) { return free, nil }
		o := s.run()
		o.expect(want, "disk")
		o.only("disk")
	}
}

func TestFreeSpace(t *testing.T) {
	if free, err := freeSpace(t.TempDir()); err != nil || free == 0 {
		t.Errorf("Expected free space, got %d, %v", free, err)
	}
}
