// Package version holds the default GitHub Actions runner version.
package version

import (
	_ "embed"
	"regexp"
)

//go:embed Dockerfile
var dockerfile string

var fromLine = regexp.MustCompile(`(?m)^FROM ghcr\.io/actions/actions-runner:(\d+\.\d+\.\d+)`)

// Default is the Actions runner version installed unless one is configured.
var Default = parse(dockerfile)

func parse(contents string) string {
	match := fromLine.FindStringSubmatch(contents)
	if match == nil {
		panic("no actions-runner version in the embedded Dockerfile")
	}
	return match[1]
}
