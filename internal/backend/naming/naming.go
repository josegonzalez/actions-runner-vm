// Package naming holds the rules for the names arvm gives runners and their
// instances, which it derives from pool names.
package naming

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

const (
	runnerPrefix = "arvm-"
	// suffixLen is the number of characters of the runner ID that end a
	// runner name.
	suffixLen = 8
	// extraLen is the length that RunnerName adds to a pool name.
	extraLen = len(runnerPrefix) + 1 + suffixLen
)

// rule describes the instance names a backend type accepts.
type rule struct {
	pattern *regexp.Regexp
	chars   string
	maxLen  int
}

// The prefix and suffix that RunnerName adds already start instance names
// with a letter and end them with a letter or digit, so only the characters
// and the length remain to check.
var (
	// Incus and LXD instance names are 1 to 63 ASCII letters, digits and
	// dashes, starting with a letter and not ending with a dash.
	hostnameRule = rule{regexp.MustCompile(`^[A-Za-z0-9-]+$`), "letters, digits and hyphens", 63}

	rules = map[types.BackendType]rule{
		types.BackendIncusVM:        hostnameRule,
		types.BackendIncusContainer: hostnameRule,
		types.BackendLXD:            hostnameRule,
		// Docker container names match [a-zA-Z0-9][a-zA-Z0-9_.-]+, and the
		// daemon refuses hostnames longer than 64 bytes on Linux.
		types.BackendDocker: {regexp.MustCompile(`^[A-Za-z0-9_.-]+$`), "letters, digits, underscores, periods and hyphens", 64},
		// OrbStack refuses machine names with other characters. Each name is
		// also the machine's hostname and DNS label under .orb.local.
		types.BackendOrbstack: {regexp.MustCompile(`^[A-Za-z0-9.-]+$`), "letters, digits, periods and hyphens", 63},
		// The Firecracker backend uses the name as a directory, hostname and
		// kernel argument.
		types.BackendFirecracker: {regexp.MustCompile(`^[a-z0-9-]+$`), "lowercase letters, digits and hyphens", 63},
	}
)

// RunnerName returns the name of a runner of a pool, which is also the name
// of its instance. id must be at least 8 characters long.
func RunnerName(pool, id string) string {
	return runnerPrefix + pool + "-" + id[:suffixLen]
}

var runnerNameRe = regexp.MustCompile(fmt.Sprintf(`^%s.+-[0-9a-f]{%d}$`, runnerPrefix, suffixLen))

// RunnerIDPrefix returns the start of the ID of a runner with a name from RunnerName,
// or nothing if the name is not one.
func RunnerIDPrefix(name string) string {
	if !runnerNameRe.MatchString(name) {
		return ""
	}
	return name[len(name)-suffixLen:]
}

// Mark returns what an instance is marked with, so that arvm knows later which server
// created it. It has the name too, since a copy of the instance keeps the mark. It is
// empty without a server.
func Mark(server, instance string) string {
	if server == "" {
		return ""
	}
	return server + "/" + instance
}

// markRe has the characters and the length of the longest names in rules. Others could make
// a mark look like more than a name where it is printed.
var markRe = regexp.MustCompile(`^([0-9a-f]{16})/([A-Za-z0-9._-]{1,64})$`)

// ParseMark returns the parts of a mark. ok is false if it is not one that Mark makes with
// the ID of a server and the name of an instance of arvm.
func ParseMark(mark string) (server, instance string, ok bool) {
	parts := markRe.FindStringSubmatch(mark)
	if parts == nil {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// ValidInstanceName reports whether a backend of the given type accepts name
// as an instance name. Unknown types accept any name.
func ValidInstanceName(backendType types.BackendType, name string) bool {
	r, ok := rules[backendType]
	if !ok {
		return true
	}
	return name != "" && len(name) <= r.maxLen && r.pattern.MatchString(name)
}

// CheckPoolName returns an error naming the rule that a pool name breaks,
// either for the API, which takes pool names in its paths, or for the
// instance names that a backend of the given type derives from it.
func CheckPoolName(backendType types.BackendType, pool string) error {
	if strings.Contains(pool, "/") || pool == "." || pool == ".." {
		return fmt.Errorf("pool names must not contain a slash or be . or .., since the API takes them in its paths")
	}
	r, ok := rules[backendType]
	if !ok {
		return nil
	}
	if !r.pattern.MatchString(pool) {
		return fmt.Errorf("%s pool names may contain only %s", backendType, r.chars)
	}
	if limit := r.maxLen - extraLen; len(pool) > limit {
		return fmt.Errorf("%s pool names must be at most %d characters, since runner names add %d to make instance names of at most %d", backendType, limit, extraLen, r.maxLen)
	}
	return nil
}
