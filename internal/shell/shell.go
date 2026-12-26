// Package shell has commands that users run or copy.
package shell

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Open is the command that opens a shell, also in an image without bash.
var Open = []string{"sh", "-c", "command -v bash >/dev/null 2>&1 && exec bash; exec sh"}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+,-]+$`)

// getwd can be replaced in tests.
var getwd = os.Getwd

// CreateToken returns the words of a command that creates an admin token for the
// server, which finds its database from any directory. If that depends on the directory
// of this process, dir is that directory, and has to be the current one. There are no
// words if that directory is needed and cannot be found out.
func CreateToken(program, config, database string) (dir string, words []string) {
	words = []string{program, "token", "create", "--name", "admin", "--scope", "admin"}
	findsConfig, findsDatabase := config == "" || filepath.IsAbs(config), filepath.IsAbs(database)
	if !findsConfig || !findsDatabase {
		current, err := getwd()
		if err != nil {
			return "", nil
		}
		if !findsConfig {
			config = filepath.Join(current, config)
		}
		if !findsDatabase {
			dir = current
		}
	}
	if config != "" {
		words = append(words, "--config", config)
	}
	return dir, words
}

// In returns a command that runs another one in a directory, if there is one.
func In(dir, command string) string {
	if dir == "" {
		return command
	}
	return "cd " + Join(dir) + " && " + command
}

// Join returns a shell command, whose words are in quotes where they need them.
func Join(words ...string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		if !plainWord.MatchString(word) {
			word = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
		}
		quoted[i] = word
	}
	return strings.Join(quoted, " ")
}
