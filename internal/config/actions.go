package config

import (
	"fmt"
	"regexp"
	"strings"
)

// CachedAction is an entry of global.cached_actions.
type CachedAction struct {
	Repository string // With its owner, but not always spelled as on GitHub
	Reference  string // A tag, branch or full commit
}

func (a CachedAction) String() string { return a.Repository + "@" + a.Reference }

var (
	actionRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9._-]+$`)
	actionReference  = regexp.MustCompile(`^[^\s\x00-\x1f\x7f]{1,255}$`)
)

// ParseCachedActions returns the entries of global.cached_actions.
func ParseCachedActions(entries []string) ([]CachedAction, error) {
	var actions []CachedAction
	seen := make(map[string]string)
	for _, entry := range entries {
		repository, reference, _ := strings.Cut(entry, "@")
		if parts := strings.SplitN(repository, "/", 3); len(parts) == 3 && actionRepository.MatchString(parts[0]+"/"+parts[1]) && actionReference.MatchString(reference) {
			return nil, fmt.Errorf("global.cached_actions must have %q without the path, as %s/%s@%s, which has all actions of the repository", entry, parts[0], parts[1], reference)
		}
		name := repository[strings.LastIndex(repository, "/")+1:]
		if !actionRepository.MatchString(repository) || name == "." || name == ".." || !actionReference.MatchString(reference) {
			return nil, fmt.Errorf("global.cached_actions must have entries such as actions/checkout@v5, got %q", entry)
		}
		key := strings.ToLower(repository) + "@" + reference
		if first, ok := seen[key]; ok {
			return nil, fmt.Errorf("global.cached_actions has the same action twice: %q and %q", first, entry)
		}
		seen[key] = entry
		actions = append(actions, CachedAction{Repository: repository, Reference: reference})
	}
	return actions, nil
}
