package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const (
	// SystemConfigDir is where arvm looks for its configuration after the
	// user's config directory.
	SystemConfigDir = "/etc/arvm"

	defaultDataDir = "/var/lib/arvm"
)

// fileNames are the names of a configuration file that Find looks for.
var fileNames = []string{"config.yaml", "config.yml", "config.toml", "config.json"}

// lstat can be replaced in tests, since root can search every directory.
var lstat = os.Lstat

// userConfigDir returns arvm's directory in $XDG_CONFIG_HOME. It returns false
// if that needs HOME, which is not set.
func userConfigDir() (string, bool) {
	return userDir("XDG_CONFIG_HOME", ".config")
}

// userDataDir returns arvm's directory in $XDG_DATA_HOME. It returns false if
// that needs HOME, which is not set.
func userDataDir() (string, bool) {
	return userDir("XDG_DATA_HOME", ".local/share")
}

// userDir follows the XDG Base Directory Specification, which ignores
// variables that are empty or a relative path.
func userDir(variable, fallback string) (string, bool) {
	base := os.Getenv(variable)
	if !filepath.IsAbs(base) {
		home := os.Getenv("HOME")
		if home == "" {
			return "", false
		}
		base = filepath.Join(home, fallback)
	}
	return filepath.Join(base, "arvm"), true
}

// Find returns the path of the configuration file in the user's config
// directory or, if that has none, in systemDir. It does not go on to systemDir
// after an error, since that could use another configuration and database
// without anyone noticing. Load reports a file that cannot be read.
func Find(systemDir string) (string, error) {
	var dirs []string
	if dir, ok := userConfigDir(); ok {
		dirs = append(dirs, dir)
	}
	dirs = append(dirs, systemDir)

	for _, dir := range dirs {
		path, err := findIn(dir)
		if err != nil {
			return "", err
		}
		if path != "" {
			return path, nil
		}
	}
	return "", fmt.Errorf("no %s found in %s: create one or use --config", strings.Join(fileNames, ", "), strings.Join(dirs, " or "))
}

// findIn returns the path of the configuration file in dir, or an empty path
// if there is none. A symlink counts even if its target is missing.
func findIn(dir string) (string, error) {
	var found []string
	for _, name := range fileNames {
		path := filepath.Join(dir, name)
		if _, err := lstat(path); err == nil {
			found = append(found, path)
		} else if !isMissing(err) {
			return "", fmt.Errorf("failed to look for a config file in %s: %w", dir, err)
		}
	}
	switch len(found) {
	case 0:
		if err := checkEmpty(dir); err != nil {
			return "", fmt.Errorf("failed to look for a config file in %s: %w", dir, err)
		}
		return "", nil
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("found more than one config file, keep one or use --config: %s", strings.Join(found, ", "))
	}
}

// isMissing reports whether err means that nothing exists at a path. That
// includes a path below something that is not a directory, such as with
// HOME=/dev/null.
func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// checkEmpty returns an error if no file was found in dir for another reason
// than that it has none or does not exist: dir is not a directory, or dir or
// one of its parents is a symlink whose target is missing.
func checkEmpty(dir string) error {
	for path := dir; ; path = filepath.Dir(path) {
		_, err := lstat(path)
		if isMissing(err) && path != filepath.Dir(path) {
			continue
		}
		if err != nil {
			return err
		}
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		if path == dir && !fi.IsDir() {
			return fmt.Errorf("%s is not a directory", dir)
		}
		return nil
	}
}

// inUserConfigDir reports whether the file at path is directly in the user's
// config directory. Symlinks to that directory are followed, but not one at
// path itself.
func inUserConfigDir(path string) bool {
	userDir, ok := userConfigDir()
	if !ok {
		return false
	}
	want, err := os.Stat(userDir)
	if err != nil {
		return false
	}
	// filepath.Dir would shorten link/.. without following the link.
	dir, _ := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	got, err := os.Stat(dir)
	return err == nil && os.SameFile(got, want)
}

// setUserDataDir makes the user's data directory the default of data_dir. It
// must be called before the other defaults are set.
func (c *Config) setUserDataDir() error {
	if c.Global.DataDir != "" {
		return nil
	}
	used := c.usesDataDir()
	dir, ok := userDataDir()
	if !ok {
		if used {
			return errors.New("no data directory: set HOME, XDG_DATA_HOME or global.data_dir")
		}
		return nil
	}
	c.Global.DataDir = dir
	c.createDataDir = used
	return nil
}

// usesDataDir reports whether the default of another setting is in data_dir.
func (c *Config) usesDataDir() bool {
	return c.Database.Path == "" || slices.ContainsFunc(c.Backends, BackendConfig.usesDataDir)
}

func (b BackendConfig) usesDataDir() bool {
	return b.Type == "firecracker" && b.Settings["data_dir"] == ""
}

// UsesDataDir reports whether the database or the files of a Firecracker backend
// are in data_dir because their own settings are not set.
func (c *Config) UsesDataDir() bool {
	return c.dataDirUsed
}

// CreatesDataDir reports whether CreateDataDir creates data_dir if it is missing.
func (c *Config) CreatesDataDir() bool {
	return c.createDataDir
}

// CreateDataDir creates the user's data directory if data_dir defaults to it,
// something is kept in it and it is missing. Any other data directory must
// already exist.
func (c *Config) CreateDataDir() error {
	if !c.createDataDir {
		return nil
	}
	if err := os.MkdirAll(c.Global.DataDir, 0o700); err != nil {
		return fmt.Errorf("failed to create the data directory: %w", err)
	}
	return nil
}
