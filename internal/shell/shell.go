// Package shell writes commands for users to copy.
package shell

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+,-]+$`)

// CreateToken returns the words of a command that creates an admin token for the
// server, which finds its database from any directory. If that depends on the directory
// of this process, dir is that directory, and has to be the current one.
func CreateToken(program, config, database string) (dir string, words []string) {
	words = []string{program, "token", "create", "--name", "admin", "--scope", "admin"}
	if config != "" {
		if path, err := filepath.Abs(config); err == nil {
			config = path
		}
		words = append(words, "--config", config)
	}
	if !filepath.IsAbs(database) {
		dir, _ = os.Getwd()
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
