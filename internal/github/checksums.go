package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// releasesURL is where every server gets the Actions runner from, also one that uses
// GitHub Enterprise Server.
const releasesURL = "https://api.github.com/repos/actions/runner/releases/tags/v"

var (
	digestPattern = regexp.MustCompile(`^sha256:([0-9a-fA-F]{64})$`)
	// notesPattern matches a checksum in the release notes, with its architecture twice.
	notesPattern = regexp.MustCompile(`<!-- BEGIN SHA linux-([a-z0-9]+) -->\s*([0-9a-fA-F]{64})\s*<!-- END SHA linux-([a-z0-9]+) -->`)
)

// RunnerChecksums returns the SHA-256 checksums of the builds for Linux that a version
// of the Actions runner has, by the architecture in their names. One that GitHub does
// not say is empty. If GitHub gives a build two different checksums, both are returned
// with a comma between them, which no file can match. It sends no token.
func (c *Client) RunnerChecksums(ctx context.Context, version string) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL+version, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.releases.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered with status %d", resp.StatusCode)
	}
	var release struct {
		Body   string `json:"body"`
		Assets []struct {
			Name   string `json:"name"`
			Digest string `json:"digest"` // null for older releases
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return nil, fmt.Errorf("unexpected answer from GitHub: %w", err)
	}

	inNotes := make(map[string][]string)
	for _, match := range notesPattern.FindAllStringSubmatch(release.Body, -1) {
		if match[1] == match[3] {
			inNotes[match[1]] = append(inNotes[match[1]], strings.ToLower(match[2]))
		}
	}
	checksums := make(map[string]string)
	for _, asset := range release.Assets {
		name, isLinux := strings.CutPrefix(asset.Name, "actions-runner-linux-")
		arch, isBuild := strings.CutSuffix(name, "-"+version+".tar.gz")
		if !isLinux || !isBuild || !isArch(arch) {
			continue
		}
		var found []string
		if match := digestPattern.FindStringSubmatch(asset.Digest); match != nil {
			found = append(found, strings.ToLower(match[1]))
		}
		for _, sum := range inNotes[arch] {
			if len(found) == 0 || found[len(found)-1] != sum {
				found = append(found, sum)
			}
		}
		checksums[arch] = strings.Join(found, ",")
	}
	if len(checksums) == 0 {
		return nil, fmt.Errorf("the release of Actions runner %s has no builds for Linux", version)
	}
	return checksums, nil
}

// isArch reports whether s is an architecture that the install script knows.
func isArch(s string) bool { return s == "x64" || s == "arm64" || s == "arm" }
