// Package version holds the default versions of the runners.
package version

import (
	_ "embed"
	"regexp"
)

var (
	//go:embed Dockerfile
	dockerfile string
	//go:embed gitea/Dockerfile
	giteaDockerfile string
)

const (
	image      = "ghcr.io/actions/actions-runner"
	giteaImage = "docker.io/gitea/runner"
)

var (
	// Default is the Actions runner version installed unless one is configured.
	Default = parse(dockerfile, image)
	// Gitea is the gitea-runner version installed unless one is configured.
	Gitea = parse(giteaDockerfile, giteaImage)
)

func parse(contents, image string) string {
	match := regexp.MustCompile(`(?m)^FROM ` + regexp.QuoteMeta(image) + `:(\d+\.\d+\.\d+)`).FindStringSubmatch(contents)
	if match == nil {
		panic("no version of " + image + " in the embedded Dockerfile")
	}
	return match[1]
}
