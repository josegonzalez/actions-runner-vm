package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const emptyYAML = "github:\n  app_id: 1\n"

// isolate gives the test an empty home directory and an empty replacement of
// /etc/arvm, and unsets both XDG variables.
func isolate(t *testing.T) (home, systemDir string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	unsetenv(t, "XDG_CONFIG_HOME")
	unsetenv(t, "XDG_DATA_HOME")
	return home, t.TempDir()
}

func unsetenv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "") // restores the variable after the test
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, content string, elem ...string) string {
	t.Helper()
	path := filepath.Join(elem...)
	mkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	mkdir(t, filepath.Dir(link))
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// checkFound expects Find to return path.
func checkFound(t *testing.T, systemDir, path string) {
	t.Helper()
	if got, err := Find(systemDir); err != nil || got != path {
		t.Errorf("Expected to find %s, got %q, %v", path, got, err)
	}
}

// checkDataDir expects a data_dir and database.path for the file at path.
func checkDataDir(t *testing.T, path, dataDir, database string) *Config {
	t.Helper()
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", path, err)
	}
	if cfg.Global.DataDir != dataDir {
		t.Errorf("%s: expected data_dir %s, got %s", path, dataDir, cfg.Global.DataDir)
	}
	if cfg.Database.Path != database {
		t.Errorf("%s: expected database.path %s, got %s", path, database, cfg.Database.Path)
	}
	return cfg
}

// checkError expects an error that contains every one of the texts.
func checkError(t *testing.T, err error, texts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Expected an error with %q", texts)
	}
	for _, text := range texts {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("Expected an error with %q, got %v", text, err)
		}
	}
}

func TestUserDirs(t *testing.T) {
	for _, tt := range []struct {
		variable, fallback string
		dir                func() (string, bool)
	}{
		{"XDG_CONFIG_HOME", ".config", userConfigDir},
		{"XDG_DATA_HOME", ".local/share", userDataDir},
	} {
		t.Run(tt.variable, func(t *testing.T) {
			home, _ := isolate(t)
			check := func(value, want string) {
				t.Helper()
				if got, ok := tt.dir(); !ok || got != want {
					t.Errorf("With %s: expected %s, got %q, %v", value, want, got, ok)
				}
			}
			check("no value", filepath.Join(home, tt.fallback, "arvm"))
			for _, value := range []string{"", "relative/dir"} {
				t.Setenv(tt.variable, value)
				check("value "+value, filepath.Join(home, tt.fallback, "arvm"))
			}
			t.Setenv(tt.variable, filepath.Join(home, "x"))
			check("an absolute path", filepath.Join(home, "x", "arvm"))
		})
	}
}

func TestFind_WithoutHome(t *testing.T) {
	_, systemDir := isolate(t)
	path := write(t, emptyYAML, systemDir, "config.yaml")

	unsetenv(t, "HOME")
	checkFound(t, systemDir, path)
	checkDataDir(t, path, "/var/lib/arvm", "/var/lib/arvm/state.db")

	t.Setenv("HOME", "")
	checkFound(t, systemDir, path)
	checkDataDir(t, path, "/var/lib/arvm", "/var/lib/arvm/state.db")
}

func TestFind_UserBeforeSystem(t *testing.T) {
	home, systemDir := isolate(t)
	write(t, emptyYAML, systemDir, "config.yaml")
	checkFound(t, systemDir, write(t, emptyYAML, home, ".config/arvm/config.yaml"))
}

func TestFind_System(t *testing.T) {
	home, systemDir := isolate(t)
	path := write(t, emptyYAML, systemDir, "config.yaml")

	checkFound(t, systemDir, path)
	checkDataDir(t, path, "/var/lib/arvm", "/var/lib/arvm/state.db")

	mkdir(t, filepath.Join(home, ".config/arvm"))
	checkFound(t, systemDir, path)
	checkDataDir(t, path, "/var/lib/arvm", "/var/lib/arvm/state.db")
}

func TestFind_Formats(t *testing.T) {
	for name, content := range map[string]string{
		"config.yml":  emptyYAML,
		"config.toml": "[github]\napp_id = 1\n",
		"config.json": `{"github": {"app_id": 1}}`,
	} {
		t.Run(name, func(t *testing.T) {
			home, systemDir := isolate(t)
			path := write(t, content, home, ".config/arvm", name)
			checkFound(t, systemDir, path)
			if cfg, err := Load(path); err != nil || cfg.GitHub.AppID != 1 {
				t.Errorf("Expected app_id 1, got %v, %v", cfg, err)
			}
		})
	}
}

func TestFind_SeveralFiles(t *testing.T) {
	home, systemDir := isolate(t)
	yaml := write(t, emptyYAML, home, ".config/arvm/config.yaml")
	toml := write(t, "", home, ".config/arvm/config.toml")

	_, err := Find(systemDir)
	checkError(t, err, yaml, toml)

	// The rule is only for the search.
	checkDataDir(t, yaml, filepath.Join(home, ".local/share/arvm"), filepath.Join(home, ".local/share/arvm/state.db"))
}

func TestFind_NoFile(t *testing.T) {
	home, systemDir := isolate(t)
	_, err := Find(systemDir)
	checkError(t, err, filepath.Join(home, ".config/arvm"), systemDir)
}

// The search finds a file that cannot be read, so that Load reports it.
func TestFind_UnreadableFile(t *testing.T) {
	for name, create := range map[string]func(t *testing.T, path string){
		"symlink to a missing file": func(t *testing.T, path string) { symlink(t, path+".missing", path) },
		"directory":                 mkdir,
	} {
		t.Run(name, func(t *testing.T) {
			home, systemDir := isolate(t)
			write(t, emptyYAML, systemDir, "config.yaml")
			path := filepath.Join(home, ".config/arvm/config.yaml")
			create(t, path)

			checkFound(t, systemDir, path)
			_, err := Load(path)
			checkError(t, err, path)
		})
	}
}

func TestFind_UnsearchableDirectory(t *testing.T) {
	home, systemDir := isolate(t)
	write(t, emptyYAML, systemDir, "config.yaml")
	dir := filepath.Join(home, ".config/arvm")
	write(t, emptyYAML, dir, "config.yaml")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if os.Geteuid() == 0 {
		// Root can search it, so fail like it would for a normal user.
		lstat = func(path string) (fs.FileInfo, error) {
			if filepath.Dir(path) == dir {
				return nil, &fs.PathError{Op: "lstat", Path: path, Err: fs.ErrPermission}
			}
			return os.Lstat(path)
		}
		t.Cleanup(func() { lstat = os.Lstat })
	}

	_, err := Find(systemDir)
	checkError(t, err, dir)
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Expected a permission error, got %v", err)
	}
}

func TestFind_NotADirectory(t *testing.T) {
	for name, create := range map[string]func(t *testing.T, dir string){
		"symlink to a missing directory": func(t *testing.T, dir string) { symlink(t, dir+".missing", dir) },
		"file":                           func(t *testing.T, dir string) { write(t, "", dir) },
	} {
		t.Run(name, func(t *testing.T) {
			home, systemDir := isolate(t)
			write(t, emptyYAML, systemDir, "config.yaml")
			dir := filepath.Join(home, ".config/arvm")
			create(t, dir)

			_, err := Find(systemDir)
			checkError(t, err, dir)
		})
	}
}

func TestFind_ParentIsBrokenSymlink(t *testing.T) {
	home, systemDir := isolate(t)
	write(t, emptyYAML, systemDir, "config.yaml")
	config := filepath.Join(home, ".config")
	symlink(t, config+".missing", config)

	_, err := Find(systemDir)
	checkError(t, err, config)

	// A directory further up is checked too.
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(config, "a/b"))
	_, err = Find(systemDir)
	checkError(t, err, config)
}

func TestFind_ParentIsNotADirectory(t *testing.T) {
	_, systemDir := isolate(t)
	path := write(t, emptyYAML, systemDir, "config.yaml")
	t.Setenv("HOME", "/dev/null")
	checkFound(t, systemDir, path)
	checkDataDir(t, path, "/var/lib/arvm", "/var/lib/arvm/state.db")
}

func TestLoad_UserDataDir(t *testing.T) {
	const system = "/var/lib/arvm"

	t.Run("file in the directory", func(t *testing.T) {
		home, systemDir := isolate(t)
		data := filepath.Join(home, ".local/share/arvm")
		path := write(t, emptyYAML, home, ".config/arvm/config.yaml")
		checkFound(t, systemDir, path)
		checkDataDir(t, path, data, filepath.Join(data, "state.db"))

		t.Chdir(filepath.Dir(path))
		checkDataDir(t, "config.yaml", data, filepath.Join(data, "state.db"))
	})

	t.Run("XDG variables", func(t *testing.T) {
		home, systemDir := isolate(t)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "c"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(home, "d"))
		path := write(t, emptyYAML, home, "c/arvm/config.yaml")
		checkFound(t, systemDir, path)
		checkDataDir(t, path, filepath.Join(home, "d/arvm"), filepath.Join(home, "d/arvm/state.db"))
	})

	t.Run("directory is a symlink", func(t *testing.T) {
		home, systemDir := isolate(t)
		data := filepath.Join(home, ".local/share/arvm")
		write(t, emptyYAML, home, "dotfiles/config.yaml")
		symlink(t, filepath.Join(home, "dotfiles"), filepath.Join(home, ".config/arvm"))
		path := filepath.Join(home, ".config/arvm/config.yaml")
		checkFound(t, systemDir, path)
		checkDataDir(t, path, data, filepath.Join(data, "state.db"))
	})

	t.Run("file is a symlink", func(t *testing.T) {
		home, systemDir := isolate(t)
		data := filepath.Join(home, ".local/share/arvm")
		target := write(t, emptyYAML, home, "dotfiles/arvm.yaml")
		path := filepath.Join(home, ".config/arvm/config.yaml")
		symlink(t, target, path)
		checkFound(t, systemDir, path)
		checkDataDir(t, path, data, filepath.Join(data, "state.db"))
		checkDataDir(t, target, system, system+"/state.db")
	})

	t.Run("symlink to the directory", func(t *testing.T) {
		home, _ := isolate(t)
		data := filepath.Join(home, ".local/share/arvm")
		write(t, emptyYAML, home, ".config/arvm/config.yaml")
		symlink(t, filepath.Join(home, ".config/arvm"), filepath.Join(home, "link"))
		checkDataDir(t, filepath.Join(home, "link/config.yaml"), data, filepath.Join(data, "state.db"))

		// link/.. is .config, and not the home directory.
		write(t, emptyYAML, home, ".config/config.yaml")
		checkDataDir(t, home+"/link/../config.yaml", system, system+"/state.db")
		checkDataDir(t, home+"/link/../arvm/config.yaml", data, filepath.Join(data, "state.db"))
	})

	t.Run("other files", func(t *testing.T) {
		home, systemDir := isolate(t)
		user := write(t, emptyYAML, home, ".config/arvm/config.yaml")
		checkDataDir(t, write(t, emptyYAML, home, "other.yaml"), system, system+"/state.db")
		checkDataDir(t, write(t, emptyYAML, home, ".config/arvm/sub/config.yaml"), system, system+"/state.db")
		// Like the systemd service, which has a HOME of its own.
		checkDataDir(t, write(t, emptyYAML, systemDir, "config.yaml"), system, system+"/state.db")

		t.Setenv("HOME", t.TempDir())
		checkDataDir(t, user, system, system+"/state.db")
	})
}

func TestLoad_NoUserDataDir(t *testing.T) {
	home, _ := isolate(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "c"))
	unsetenv(t, "HOME")

	_, err := Load(write(t, emptyYAML, home, "c/arvm/config.yaml"))
	checkError(t, err, "HOME", "XDG_DATA_HOME", "data_dir")

	path := write(t, "global:\n  data_dir: /srv/arvm\n", home, "c/arvm/config.yaml")
	checkDataDir(t, path, "/srv/arvm", "/srv/arvm/state.db")
}

func TestLoad_UserConfigSettings(t *testing.T) {
	home, _ := isolate(t)
	data := filepath.Join(home, ".local/share/arvm")
	load := func(content, dataDir, database string) *Config {
		t.Helper()
		return checkDataDir(t, write(t, content, home, ".config/arvm/config.yaml"), dataDir, database)
	}

	db := filepath.Join(home, "x.db")
	load("database:\n  path: "+db+"\n", data, db)
	load("global:\n  data_dir: /srv/arvm\n", "/srv/arvm", "/srv/arvm/state.db")

	cfg := load("backends:\n  - name: fc\n    type: firecracker\n", data, filepath.Join(data, "state.db"))
	if got, want := cfg.Backends[0].Settings["data_dir"], filepath.Join(data, "firecracker"); got != want {
		t.Errorf("Expected the firecracker data_dir %s, got %s", want, got)
	}
}

func TestCreateDataDir(t *testing.T) {
	home, _ := isolate(t)
	data := filepath.Join(home, ".local/share/arvm")

	cfg, err := Load(write(t, emptyYAML, home, ".config/arvm/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(data); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected Load to create nothing, got %v", err)
	}
	if err := cfg.CreateDataDir(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(data); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("Expected mode 0700, got %v, %v", fi, err)
	}

	if err := os.Chmod(data, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := cfg.CreateDataDir(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(data); err != nil || fi.Mode().Perm() != 0o750 {
		t.Errorf("Expected an existing directory to keep its mode, got %v, %v", fi, err)
	}

	// A data_dir in the file is never created, even if it is the same one.
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(write(t, "global:\n  data_dir: "+data+"\n", home, ".config/arvm/config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.CreateDataDir(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(data); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Expected a data_dir in the file not to be created, got %v", err)
	}
}

func TestUsesDataDir(t *testing.T) {
	home, _ := isolate(t)
	db := "database:\n  path: " + filepath.Join(home, "x.db") + "\n"
	kernel := "backends:\n  - name: fc\n    type: firecracker\n    settings:\n      kernel: /k\n"
	for _, tt := range []struct {
		name, content string
		uses, creates bool
	}{
		{"defaults", emptyYAML, true, true},
		{"data_dir in the file", "global:\n  data_dir: /srv/arvm\n", true, false},
		{"database elsewhere", db, false, false},
		{"Firecracker", db + kernel, true, true},
		{"nothing in it", db + kernel + "      data_dir: /srv/fc\n", false, false},
	} {
		cfg, err := Load(write(t, tt.content, home, ".config/arvm/config.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.UsesDataDir(); got != tt.uses {
			t.Errorf("Expected %v for UsesDataDir with %s, got %v", tt.uses, tt.name, got)
		}
		if got := cfg.CreatesDataDir(); got != tt.creates {
			t.Errorf("Expected %v for CreatesDataDir with %s, got %v", tt.creates, tt.name, got)
		}
	}
}
