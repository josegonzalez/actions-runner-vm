package hide

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// IsFile reports whether the value of a setting for the path of a file may be
// printed. What was set by mistake can be anything, such as a password, so it is only
// a path if the file exists, or if it starts like one.
func IsFile(value string) bool {
	if !IsPath(value) {
		return false
	}
	for _, prefix := range []string{"/", "./", "../", "~/"} {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	_, err := os.Lstat(value)
	return err == nil
}

// NoFile says that a setting does not have the path of a file, without its value.
func NoFile(setting string) string {
	return setting + " is not the path of a file that can be read. A relative path is looked up from the directory where arvm runs"
}

// FileError returns an error about the file of a setting. The value and err, which can
// have it too, are only in it if IsFile allows that.
func FileError(setting, value string, err error) error {
	if !IsFile(value) {
		return errors.New(NoFile(setting))
	}
	return fmt.Errorf("cannot use %s: %w", setting, err)
}

// File names the setting of a file, with its value if IsFile allows that.
func File(setting, value string) string {
	if !IsFile(value) {
		return setting
	}
	return setting + " (" + value + ")"
}

// ReadFile returns the contents of the file of a setting.
func ReadFile(setting, path string) ([]byte, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, FileError(setting, path, err)
	}
	return content, nil
}
