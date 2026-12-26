package doctor

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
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
	dir := filepath.Join(s.home, ".local/share/arvm")
	found := o.expect(Problem, "data directory", "may not create it in "+s.home)
	command := "chmod u+rwx " + s.home + " && install -d -m 700 " + dir
	if want := "Create it for the user that runs the server, such as: " + command; found.fix != want {
		t.Errorf("Expected %s, got %s", want, found.fix)
	}
	o.expect(Skipped, "database")
	o.only("data directory", "database")

	s.shell(command)
	s.check().expect(OK, "data directory", dir)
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
	fix := o.expect(Problem, "data directory", dir+" does not exist").fix
	if want := "install -d -m 700 '" + dir + "'"; os.Geteuid() != 0 && !strings.HasSuffix(fix, "such as: "+want) {
		t.Errorf("Expected %s, got %s", want, fix)
	}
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

// shell runs a command that a fix has.
func (s *setup) shell(command string) {
	s.t.Helper()
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil {
		s.t.Fatalf("%s: %v: %s", command, err, out)
	}
}

// closed ignores that everyone can write to a directory such as /tmp.
func closed(_ string, info fs.FileInfo) (int, fs.FileMode) {
	return uidOf(info), info.Mode().Perm() &^ 0o022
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
			want := "Run: chmod u+rw " + path
			if suffix == ".lock" {
				want = "Stop arvm, then run: rm -f " + path
			}
			if fix := o.expect(Problem, "database", path).fix; fix != want {
				t.Errorf("Expected %s, got %s", want, fix)
			}
			o.only("database")
			if suffix == ".lock" {
				s.shell("rm -f " + path)
				s.check().only()
			}
		})
	}
}

// A command is not cut off like other text.
func TestDatabase_LongPath(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	dir := filepath.Join(s.home, strings.Repeat("a", 200))
	file := s.write(filepath.Join(dir, "state.db"), "", 0o400)
	s.write(file+"-wal", "", 0o400)
	s.write(file+"-shm", "", 0o400)
	s.rest += "database: {path: " + file + "}\n"
	if got := s.run().expect(Problem, "database").fix; !strings.HasSuffix(got, "chmod u+rw "+file+" "+file+"-wal "+file+"-shm") {
		t.Errorf("Expected the whole command, got %s", got)
	}
}

func TestDatabase_OtherContents(t *testing.T) {
	change := func(commands string) func(*testing.T, *setup, string) {
		return func(t *testing.T, s *setup, file string) {
			db, err := sql.Open("sqlite", file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(commands); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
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
		}, Problem, []string{"state.db is a directory"}},
		{"lock is a link", func(t *testing.T, s *setup, file string) {
			if err := os.Remove(file + ".lock"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/dev/null", file+".lock"); err != nil {
				t.Fatal(err)
			}
		}, Problem, []string{"state.db.lock is not a regular file"}},
		{"older version", change("DROP TABLE settings"), Skipped, []string{"cannot tell whether the runners", "the next start updates it"}},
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
		{"another table", change("DROP TABLE api_tokens; CREATE TABLE api_tokens (id TEXT)"), Problem, []string{"its tables are not those of arvm", "api_tokens.", "replace the file by a copy"}},
		{"table without an indexed column", change("DROP TABLE runners; CREATE TABLE runners (id TEXT)"), Problem, []string{"its tables are not those of arvm", "pool_id"}},
		{"unknown column", change("ALTER TABLE events RENAME TO x; CREATE TABLE events (id INTEGER PRIMARY KEY, timestamp, event_type, entity_type, entity_id, data, actor, other TEXT NOT NULL)"), Problem, []string{"events has an unknown column other"}},
		{"view instead of a table", change("DROP TABLE pools; CREATE VIEW pools AS SELECT 1 AS name, 1 AS enabled, 1 AS current_runners, 1 AS updated_at"), Problem, []string{"pools."}},
		{"view instead of an index", change("DROP INDEX idx_jobs_status; CREATE VIEW idx_jobs_status AS SELECT 1"), Problem, []string{"idx_jobs_status"}},
		{"table of another program", change("CREATE TABLE other (id TEXT NOT NULL)"), OK, nil},
		{"another journal mode", change("PRAGMA journal_mode = DELETE"), OK, nil},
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
			got := o.expect(tt.want, "database", tt.parts...)
			if strings.Contains(got.text+got.fix, "api_url") {
				t.Errorf("Expected nothing about github.api_url, got %+v", got)
			}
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
	s.opts.Owner = closed
	me, sudo := testUser()
	o := s.run()
	o.expect(Warning, "data directory", "belongs to "+me, "runs as root", sudo+" /opt/arvm doctor --config ")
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

// testUser returns how the user of the tests is named, and the start of a command
// for that user.
func testUser() (name, sudo string) {
	name, found := userName(os.Geteuid())
	if !found {
		return "user " + name, "sudo -H -u '#" + name + "'"
	}
	return name, "sudo -H -u " + name
}

func TestFreeSpace(t *testing.T) {
	if free, err := freeSpace(t.TempDir()); err != nil || free == 0 {
		t.Errorf("Expected free space, got %d, %v", free, err)
	}
}

// Other programs need these directories, so only a new one may be given to arvm.
func TestFiles_SharedDirectories(t *testing.T) {
	notRoot(t)
	fresh := regexp.MustCompile(`Create a directory that only arvm uses, such as: sudo install -d -m 700 -o \S+ (\S+)\. Then set (\S+) to (\S+)$`)
	for _, dir := range []string{"/etc", "/usr/local", "/var/lib", "/"} {
		if err := syscall.Access(dir, writable); err == nil || errors.Is(err, syscall.EROFS) {
			continue
		}
		file := filepath.Join(dir, "arvm-doctor-test.db")
		for name, change := range map[string]func(s *setup){
			"global.data_dir": func(s *setup) { s.global = "global: {data_dir: " + dir + "}\n" },
			"database.path":   func(s *setup) { s.rest += "database: {path: " + file + "}\n" },
			"link": func(s *setup) {
				link := filepath.Join(s.home, ".local/share/arvm/state.db")
				s.write(filepath.Join(filepath.Dir(link), "x"), "", 0o600)
				if err := os.Symlink(file, link); err != nil {
					t.Fatal(err)
				}
			},
		} {
			s := newSetup(t)
			change(s)
			o := s.run()
			setting, line := "database.path", "database"
			if name == "global.data_dir" {
				setting, line = name, "data directory"
			}
			fix := o.expect(Problem, line).fix
			match := fresh.FindStringSubmatch(fix)
			if match == nil || match[2] != setting || !strings.HasPrefix(match[3], match[1]) {
				t.Errorf("Expected a new directory for %s with %s in %s, got %s", setting, name, dir, fix)
				continue
			}
			if _, err := os.Lstat(match[1]); !os.IsNotExist(err) {
				t.Errorf("Expected a directory that does not exist, got %s, %v", match[1], err)
			}
			if strings.Contains(o.text, "chown") || strings.Contains(o.text, "chmod") {
				t.Errorf("Expected no change of %s, got:\n%s", dir, o.text)
			}
		}
	}
}

func TestCreate(t *testing.T) {
	d := &doctor{Options: newSetup(t).opts}
	d.setDefaults()
	d.Euid = os.Geteuid
	if got := d.create("/srv/arvm-doctor-test", "global.data_dir"); !strings.HasSuffix(got, " /srv/arvm-doctor-test") {
		t.Errorf("Expected a command for the directory, got %s", got)
	}
	// Missing on some systems, but not only for arvm there either
	for _, dir := range sharedDirs {
		if got := d.create(dir, "global.data_dir"); !strings.HasPrefix(got, "Create a directory that only arvm uses") || strings.Contains(got, " "+dir+".") {
			t.Errorf("Expected another directory than %s, got %s", dir, got)
		}
	}
}

func TestFiles_LinkedDirectory(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	target := filepath.Join(s.home, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(s.home, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	s.global = "global: {data_dir: " + link + "}\n"
	s.run().only()

	s.write(filepath.Join(target, "state.db"), "", 0o400)
	if fix := s.check().expect(Problem, "database", "The directory of the file is a link").fix; strings.Contains(fix, "chmod") {
		t.Errorf("Expected no command through a link, got %s", fix)
	}
	s.chmod(target, 0o500)
	if fix := s.check().expect(Problem, "data directory", "which is a link").fix; strings.Contains(fix, "chmod") {
		t.Errorf("Expected no command through a link, got %s", fix)
	}
}

func TestDatabase_LinkedSideFiles(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		for _, kind := range []string{"link", "broken link", "hard link"} {
			s := newSetup(t)
			db, dir := s.database(s.server(), 0)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			other := filepath.Join(s.home, "other")
			if kind != "broken link" {
				s.write(other, "", 0o400)
			}
			create := os.Symlink
			want := "state.db" + suffix + " is a link"
			if kind == "hard link" {
				create, want = os.Link, "has more than one name"
			}
			if err := create(other, filepath.Join(dir, "state.db"+suffix)); err != nil {
				t.Fatal(err)
			}
			if fix := s.run().expect(Problem, "database", want).fix; strings.Contains(fix, "chmod") || strings.Contains(fix, "chown") {
				t.Errorf("Expected no command for a %s, got %s", kind, fix)
			}
		}
	}
}

func TestDatabase_NoRegularFile(t *testing.T) {
	for kind, create := range map[string]func(path string) error{
		"pipe":      func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"directory": func(path string) error { return os.Mkdir(path, 0o700) },
	} {
		for _, suffix := range store.FileSuffixes {
			if suffix == "" && kind == "directory" {
				continue // See TestDatabase_IsDirectory
			}
			s := newSetup(t)
			db, dir := s.database(s.server(), 0)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "state.db"+suffix)
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if err := create(path); err != nil {
				t.Fatal(err)
			}
			want := "SQLite makes this file itself"
			if suffix == "" {
				want = "Set another database.path"
			}
			if fix := s.run().expect(Problem, "database", path+" is not a regular file").fix; !strings.HasPrefix(fix, want) {
				t.Errorf("Expected %q for a %s, got %s", want, kind, fix)
			}
		}
	}
}

// A server creates the database while doctor waits for that. The result must be about the
// new one.
func TestDatabase_CreatedMeanwhile(t *testing.T) {
	s := newSetup(t)
	db, dir := s.database(s.server(), 0)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "state.db")
	created, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s.write(file, "", 0o600)
	s.write(file+"-journal", "left", 0o600)
	synctest.Test(t, func(t *testing.T) {
		d := &doctor{Options: Options{}, cfg: &config.Config{Database: config.DatabaseConfig{Path: file}}}
		d.setDefaults()
		go func() {
			time.Sleep(50 * time.Millisecond)
			if err := errors.Join(os.WriteFile(file, created, 0o600), os.Remove(file+"-journal")); err != nil {
				t.Error(err)
			}
		}()
		if r := d.database(t.Context(), file); r.Status != OK || r.Text != file {
			t.Errorf("Expected the new database to be fine, got %+v", r)
		}
	})
}

func TestDatabase_IsDirectory(t *testing.T) {
	s := newSetup(t)
	dir := filepath.Join(s.home, "db")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rest := s.rest
	for _, path := range []string{dir, dir + "/", dir + "/.", s.home + "/missing/", "/usr/lib", "file:" + dir + "/"} {
		s.rest = rest + "database: {path: '" + path + "'}\n"
		s.run().expect(Problem, "database", " is a directory", "database.path")
	}
}

// The parent of a link is not the directory that has it.
func TestDatabase_ParentOfLink(t *testing.T) {
	s := newSetup(t)
	s.write(filepath.Join(s.home, "a", "b", "x"), "", 0o600)
	if err := os.Symlink(filepath.Join(s.home, "a", "b"), filepath.Join(s.home, "link")); err != nil {
		t.Fatal(err)
	}
	s.write(filepath.Join(s.home, "a", "state.db"), "no database, but a text", 0o600)
	s.rest += "database: {path: '" + s.home + "/link/../state.db'}\n"
	s.run().expect(Problem, "database", "not a database")
}

func TestDatabase_RelativeDataDirectory(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	t.Chdir(s.home)
	s.global = "global: {data_dir: data}\n"
	o := s.run()
	o.expect(Problem, "data directory")
	o.expect(Skipped, "database", `"data directory"`)
}

// doctor has the same result as opening the database with the same options.
func TestDatabase_Options(t *testing.T) {
	for _, tt := range []struct {
		path string // DB is the path of the file
		want Status
	}{
		{"DB?x=y", OK},
		{"DB?_pragma=foreign_keys(1)", Problem},
		{"DB?_pragma=foreign_keys(1)&x=", OK},
		{"DB?_pragma=no such pragma(", Problem},
		{"DB?_txlock=nope", Problem},
		{"file:DB", OK},
		{"file:DB?mode=rwc&x=", OK},
		{"file:DB?mode=rwc", Problem},
		{"file:DB?mode=ro&x=", Problem},
		{"file:DB?mode=rw&x=", Problem},
		{"file:DB?immutable=1&x=", Problem},
		{"file:DB?vfs=nope&x=", Problem},
		{"file://hostDB", Problem},
		{"file://localhostDB", OK},
		{":memory:", OK},
		{":memory:?_txlock=nope", Problem},
		{"file::memory:?cache=shared", Problem},
		{"file::memory:?cache=shared&x=", OK},
	} {
		t.Run(tt.path, func(t *testing.T) {
			s := newSetup(t)
			s.write(filepath.Join(s.home, "db", "x"), "", 0o600)
			path := strings.ReplaceAll(tt.path, "DB", filepath.Join(s.home, "db", "state.db"))
			s.rest += "database: {path: '" + path + "'}\n"
			s.run()
			before := snapshot(t, s.home)
			s.check().expect(tt.want, "database")
			expectSame(t, before, snapshot(t, s.home))

			db, err := store.New(path)
			if err == nil {
				err = db.Close()
			}
			if (err == nil) != (tt.want == OK) {
				t.Errorf("Expected %s to fit what the server does, which is %v", tt.want, err)
			}
		})
	}
}

// A new database would hide that a restore did not finish. arvm serve then exits.
func TestDatabase_InterruptedRestore(t *testing.T) {
	for _, name := range []string{"state.db.before-restore-20261225T100000Z", "state.db.restore-123"} {
		s := newSetup(t)
		dir := filepath.Join(s.home, ".local/share/arvm")
		left := s.write(filepath.Join(dir, name), "", 0o600)
		file := filepath.Join(dir, "state.db")
		found := s.run().expect(Problem, "database", file+" is missing, but there is "+strconv.Quote(left), "arvm database restore")
		if found.fix != store.InterruptedRestoreAdvice || strings.Contains(found.text, found.fix) {
			t.Errorf("Expected the advice once, got %+v", found)
		}
		if _, err := store.NewLocked(file, logging.New("error")); err == nil || err.Error() != found.text+". "+found.fix {
			t.Errorf("Expected the error of the server, got %v", err)
		}

		s.write(file, "", 0o600)
		s.check().only()
	}
}

// Another user could change the files while root reads them.
func TestDatabase_NotOpenedAsRoot(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	s.opts.Euid = func() int { return 0 }
	s.opts.Owner = closed
	dir := filepath.Join(s.home, "db")
	file := s.write(filepath.Join(dir, "state.db"), "no database, but a text", 0o600)
	s.rest += "database: {path: " + file + "}\n"
	me, sudo := testUser()
	o := s.run()
	o.expect(Skipped, "database", "root does not use a database that another user can change, and ", sudo+" /opt/arvm doctor --config ")

	// Without a database, only the directory limits the check
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	s.check().expect(Warning, "database", dir+" belongs to "+me)
}

func TestUntrusted(t *testing.T) {
	s := newSetup(t)
	link := filepath.Join(s.home, "link.db")
	if err := os.Symlink("/etc/hosts", link); err != nil {
		t.Fatal(err)
	}
	own := s.write(filepath.Join(s.home, "state.db"), "", 0o600)
	s.opts.Owner = closed
	_, sudo := testUser()
	for path, want := range map[string]string{
		"/etc/hosts":               "",
		"/tmp/arvm-doctor-test.db": "/tmp can be changed by other users. If the server runs as root",
		// The temporary directory itself can be the first one that others can change
		own:  "Run this as the user of the server, such as: " + sudo,
		link: errForeign.Error(),
	} {
		if want != "" && path != "/tmp/arvm-doctor-test.db" && os.Geteuid() == 0 {
			continue
		}
		cfg := &config.Config{}
		cfg.Database.Path = path
		d := &doctor{Options: s.opts, cfg: cfg}
		file, err := databaseFile(path)
		if err != nil {
			t.Fatal(err)
		}
		got := d.untrusted(file)
		if (got == nil) != (want == "") || got != nil && !strings.Contains(got.Text, want) {
			t.Errorf("Expected %q for %s, got %+v", want, path, got)
		}
	}
}

func TestUserWithoutName(t *testing.T) {
	const uid = 54321
	if _, err := user.LookupId("54321"); err == nil {
		t.Skip("the user exists")
	}
	d := &doctor{Options: newSetup(t).opts}
	d.Owner = func(string, fs.FileInfo) (int, fs.FileMode) { return 0, 0o755 } // Others can write to /opt on some systems
	d.setDefaults()
	d.Euid = func() int { return uid }
	if got, want := d.install("/x"), "sudo install -d -m 700 -o 54321 /x"; got != want {
		t.Errorf("Expected %s, got %s", want, got)
	}
	if got, want := d.asUser(uid, "/c"), "sudo -H -u '#54321' /opt/arvm doctor --config /c"; got != want {
		t.Errorf("Expected %s, got %s", want, got)
	}
	if got := who(uid); got != "user 54321" {
		t.Errorf("Expected a number, got %s", got)
	}
}

func TestDeniedFiles_OfOthers(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	d := &doctor{Options: s.opts}
	d.setDefaults()
	info, err := os.Stat("/etc/hosts") // Belongs to root
	if err != nil {
		t.Fatal(err)
	}
	file := s.write(filepath.Join(s.home, "db", "state.db"), "", 0o600)
	want := "stop arvm and change the owner to " + who(d.Euid()) + " for: " + file + ", " + file + "-wal"
	if fix := d.deniedFiles(info, true, os.ErrPermission, file, file+"-wal").Fix; !strings.HasSuffix(fix, want) || strings.Contains(fix, "chown") {
		t.Errorf("Expected %s and no command, got %s", want, fix)
	}
}

// Another user could replace a directory between the checks and a command with sudo.
func TestInstall(t *testing.T) {
	const me, other = 54321, 54322 // Not the user of the tests
	for _, tt := range []struct {
		name   string
		euid   int
		owner  int // Of the directory in which the new one is
		parent int // Of the directory above it
		mode   fs.FileMode
		want   string
	}{
		{"only root", me, 0, 0, 0o755, "sudo install -d -m 700 -o "},
		{"others can write", me, 0, 0, 0o777, ""},
		{"of the group", me, 0, 0, 0o775, ""},
		{"another user", me, other, 0, 0o755, ""},
		{"another user above", me, 0, other, 0o755, ""},
		{"this user above", me, 0, me, 0o755, ""},
	} {
		s := newSetup(t)
		dir := filepath.Join(s.home, "a", "b")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		home, err := filepath.EvalSymlinks(s.home)
		if err != nil {
			t.Fatal(err)
		}
		d := &doctor{Options: s.opts}
		d.Euid = func() int { return tt.euid }
		d.Owner = func(path string, _ fs.FileInfo) (int, fs.FileMode) {
			switch path {
			case filepath.Join(home, "a", "b"):
				return tt.owner, tt.mode
			case filepath.Join(home, "a"):
				return tt.parent, 0o755
			}
			return 0, 0o755
		}
		d.setDefaults()
		got := d.install(filepath.Join(dir, "new", "arvm"))
		if tt.want == "" && got != "" || !strings.HasPrefix(got, tt.want) {
			t.Errorf("%s: expected %q, got %q", tt.name, tt.want, got)
		}
	}

	s := newSetup(t)
	d := &doctor{Options: s.opts}
	d.Euid = os.Geteuid
	d.setDefaults()
	dir := filepath.Join(s.home, "x", "arvm")
	want := "install -d -m 700 " + dir
	if os.Geteuid() == 0 {
		// The temporary directory is open for others on Linux
		d.Owner = func(string, fs.FileInfo) (int, fs.FileMode) { return 0, 0o777 }
		want = ""
	}
	if got := d.install(dir); got != want {
		t.Errorf("Expected %q in a directory of this user, got %q", want, got)
	}
	d.Owner = func(string, fs.FileInfo) (int, fs.FileMode) { return 0, 0o777 }
	want = "Create a directory that only arvm uses, for example in /var/lib, and set global.data_dir to a path in it"
	if got := d.ownDir("global.data_dir"); got != want {
		t.Errorf("Expected %s, got %s", want, got)
	}
}

// sudo must not start a program that someone else can replace.
func TestAsUser(t *testing.T) {
	owners := map[string]int{}
	modes := map[string]fs.FileMode{}
	d := &doctor{Options: newSetup(t).opts}
	d.Owner = func(path string, _ fs.FileInfo) (int, fs.FileMode) { return owners[path], 0o755 | modes[path] }
	d.setDefaults()
	want := d.asUser(1000, "/etc/hosts")
	if !strings.HasSuffix(want, " /opt/arvm doctor --config /etc/hosts") {
		t.Fatalf("Expected a command, got %q", want)
	}
	etc, err := filepath.EvalSymlinks("/etc")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/opt", etc, etc + "/hosts"} {
		owners[path] = 1000
		if got := d.asUser(1000, "/etc/hosts"); got != want {
			t.Errorf("Expected %s if %s belongs to that user, got %q", want, path, got)
		}
		owners[path] = 1001
		if got := d.asUser(1000, "/etc/hosts"); got != "" {
			t.Errorf("Expected no command if %s belongs to another user, got %s", path, got)
		}
		delete(owners, path)
		modes[path] = 0o020
		if got := d.asUser(1000, "/etc/hosts"); got != "" {
			t.Errorf("Expected no command if a group can change %s, got %s", path, got)
		}
		delete(modes, path)
	}
	d.Program = "arvm"
	if got := d.asUser(1000, "/etc/hosts"); got != "" {
		t.Errorf("Expected no command for a program in PATH, got %s", got)
	}
}

func TestLockFile_LinkedDirectory(t *testing.T) {
	notRoot(t)
	s := newSetup(t)
	d := &doctor{Options: s.opts}
	d.setDefaults()
	s.write(filepath.Join(s.home, "real", "state.db.lock"), "", 0)
	link := filepath.Join(s.home, "link")
	if err := os.Symlink("real", link); err != nil {
		t.Fatal(err)
	}
	if got := d.lockFile(filepath.Join(link, "state.db.lock")); got == nil || got.Fix != "Stop arvm and remove the file" {
		t.Errorf("Expected no command through a link, got %+v", got)
	}
}

// doctor runs the definitions of a database on its copy in memory.
func TestDatabase_SecondStatement(t *testing.T) {
	for _, suffix := range []string{"; ATTACH DATABASE 'FILE' AS other", "; CREATE TABLE second (id TEXT)", ";\nSELECT 1"} {
		s := newSetup(t)
		db, dir := s.database(s.server(), 0)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(s.home, "created")
		change, err := sql.Open("sqlite", filepath.Join(dir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		change.SetMaxOpenConns(1)
		for _, command := range []string{"CREATE TABLE extra (id TEXT)", "PRAGMA writable_schema = ON"} {
			if _, err := change.Exec(command); err != nil {
				t.Fatal(err)
			}
		}
		result, err := change.Exec("UPDATE sqlite_master SET sql = sql || ? WHERE name = 'extra'", strings.ReplaceAll(suffix, "FILE", other))
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); n != 1 || err != nil {
			t.Fatalf("Expected one changed definition, got %d, %v", n, err)
		}
		if err := change.Close(); err != nil {
			t.Fatal(err)
		}
		o := s.run()
		o.expect(Problem, "database", "malformed database schema (extra)")
		if _, err := os.Lstat(other); !os.IsNotExist(err) {
			t.Errorf("Expected no other file, got %v", err)
		}
	}
}

// Options can have a password, for example of a driver for encrypted files.
func TestDatabase_OptionsAreNotPrinted(t *testing.T) {
	for _, path := range []string{"DB?_pragma=key('hunter2')(", "file:DB?vfs=hunter2&x=", "DB?_txlock=hunter2", ":memory:?_txlock=hunter2", "file:DB/?x=hunter2", "file://hunter2DB"} {
		s := newSetup(t)
		s.write(filepath.Join(s.home, "db", "x"), "", 0o600)
		s.rest += "database: {path: \"" + strings.ReplaceAll(path, "DB", filepath.Join(s.home, "db", "state.db")) + "\"}\n"
		o := s.run()
		o.expect(Problem, "database", "database.path")
		if strings.Contains(o.text, "hunter2") {
			t.Errorf("Expected no value of %s in:\n%s", path, o.text)
		}
	}
}

// arvm cannot create a directory below a link to nothing, and sudo must not.
func TestFiles_BrokenLinkInPath(t *testing.T) {
	s := newSetup(t)
	link := filepath.Join(s.home, "link")
	if err := os.Symlink("missing", link); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(link, "a", "arvm")
	d := &doctor{Options: s.opts}
	d.Owner = func(string, fs.FileInfo) (int, fs.FileMode) { return 0, 0o755 }
	d.setDefaults()
	if got := d.install(dir); got != "" {
		t.Errorf("Expected no command below a broken link, got %s", got)
	}
	want := link + " is a link to something that does not exist"
	if got := d.canCreate(dir, "x"); got == nil || got.Text != want {
		t.Errorf("Expected %s, got %+v", want, got)
	}
	s.global = "global: {data_dir: " + dir + "}\n"
	s.run().expect(Problem, "data directory", want)
}

func TestDenied_Hints(t *testing.T) {
	s := newSetup(t)
	d := &doctor{Options: s.opts}
	d.Euid = func() int { return 54321 }
	d.setDefaults()
	info, err := os.Stat("/etc/hosts") // Belongs to root
	if err != nil {
		t.Fatal(err)
	}
	file := s.write(filepath.Join(s.home, "state.db"), "", 0o600)
	for _, open := range []bool{false, true} {
		mode, want := fs.FileMode(0o755), "If the server runs as root, use: sudo -H -u root /opt/arvm doctor. "
		if open {
			mode, want = 0o777, "If the server runs as root, run this command as that user. "
		}
		d.Owner = func(string, fs.FileInfo) (int, fs.FileMode) { return 0, mode }
		if fix := d.deniedDir("/etc", "global.data_dir", info, os.ErrPermission).Fix; !strings.HasPrefix(fix, want+"Otherwise: Create a directory") {
			t.Errorf("Expected %q first, got %s", want, fix)
		}
		if fix := d.deniedFiles(info, true, os.ErrPermission, file).Fix; !strings.HasPrefix(fix, want) {
			t.Errorf("Expected %q first, got %s", want, fix)
		}
		if fix := d.deniedFiles(info, false, os.ErrPermission, file).Fix; !strings.HasPrefix(fix, "The file has more than one name (hard links), so first find out why. "+want) {
			t.Errorf("Expected a hint about the names, got %s", fix)
		}
	}
}

// A pause and disabled pools are shown whether or not a server runs, and without a
// change of its files.
func TestDatabase_Paused(t *testing.T) {
	s := newSetup(t)
	s.pools += "  - {name: p2, backend: local, labels: [linux], enabled: false, instance: {image: x}}\n" +
		"  - {name: p3, backend: local, labels: [linux], instance: {image: x}}\n"
	db, _ := s.database(s.server(), 0)
	if err := errors.Join(
		db.UpsertPoolState(&store.PoolState{Name: "p2", Enabled: true}),
		db.UpsertPoolState(&store.PoolState{Name: "p3", Enabled: true}),
		db.SetSetting(store.SettingPausedSince, "2026-01-02T03:04:05Z"),
		db.UpsertPoolState(&store.PoolState{Name: "p1"}),
		db.UpsertPoolState(&store.PoolState{Name: "gone"}),
	); err != nil {
		t.Fatal(err)
	}
	s.run()
	check := func() {
		t.Helper()
		before := snapshot(t, s.home)
		o := s.check()
		expectSame(t, before, snapshot(t, s.home))
		var got []string
		for _, l := range o.find("database") {
			got = append(got, l.status+" "+l.fix)
		}
		if want := []string{"ok ", "warning Run: arvmctl resume", "warning Run: arvmctl pool enable p1", "warning Run: arvmctl pool disable p2"}; !slices.Equal(got, want) {
			t.Errorf("Expected %q, got %q in:\n%s", want, got, o.text)
		}
		if !strings.Contains(o.text, "paused since 2026-01-02T03:04:05Z") {
			t.Errorf("Expected the time of the pause, got:\n%s", o.text)
		}
		for _, want := range []string{"the pool p1 is disabled by a command, so it gets no runners", "the pool p2 is enabled by a command, so it gets runners"} {
			if !strings.Contains(o.text, want) {
				t.Errorf("Expected %q, got:\n%s", want, o.text)
			}
		}
	}
	check()
	if err := errors.Join(db.DeleteSetting("none"), db.Close()); err != nil {
		t.Fatal(err)
	}
	check()
}

// Only an edited database has no time.
func TestDatabase_PausedWithoutTime(t *testing.T) {
	s := newSetup(t)
	db, _ := s.database(s.server(), 0)
	if err := db.SetSetting(store.SettingPausedSince, ""); err != nil {
		t.Fatal(err)
	}
	if found := s.run().find("database"); len(found) != 2 || found[1].text != "arvm is paused, so it creates no runners" {
		t.Errorf("Expected a pause without a time, got %+v", found)
	}
}

// SQLite would take it for a new database and delete the other file.
func TestDatabase_EmptyWithSideFile(t *testing.T) {
	for suffix, left := range map[string]string{"-wal": "", "-shm": "", "-journal": "left"} {
		s := newSetup(t)
		db, dir := s.database(s.server(), 0)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		file := s.write(filepath.Join(dir, "state.db"), "", 0o600)
		s.write(file+suffix, left, 0o600)
		s.run()
		before := snapshot(t, s.home)
		o := s.check()
		if fix := o.expect(Problem, "database", "is empty, but has a -wal, -shm or -journal file").fix; !strings.Contains(fix, "arvm database restore") {
			t.Errorf("Expected to be told to restore a backup, got %s", fix)
		}
		o.only("database")
		expectSame(t, before, snapshot(t, s.home))
	}
}
