package orbstack

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"

	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
)

// Version is a version of Orbstack.
type Version [3]int

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// Before reports whether v is older than other.
func (v Version) Before(other Version) bool { return slices.Compare(v[:], other[:]) < 0 }

var (
	isolationVersion = Version{2, 1, 2}
	limitsVersion    = Version{2, 2, 0}

	versionPattern = regexp.MustCompile(`(?m)^(?:Version:\s*)?v?(\d{1,6})\.(\d{1,6})\.(\d{1,6})\b`)
)

// InstalledVersion returns the version of Orbstack on this Mac.
func InstalledVersion(ctx context.Context) (Version, error) {
	output, err := cli.Output(ctx, exec.CommandContext(ctx, "orb", "version"))
	if err != nil {
		return Version{}, fmt.Errorf("orb CLI not available: %w", err)
	}
	match := versionPattern.FindSubmatch(output)
	if match == nil {
		return Version{}, errors.New("orb printed no version that arvm can read")
	}
	var v Version
	for i := range v {
		if v[i], err = strconv.Atoi(string(match[i+1])); err != nil {
			return Version{}, err
		}
	}
	return v, nil
}

// NeedsVersion returns the oldest version that can create the backend's machines,
// and the settings that need it. limits is whether a pool sets cpus, memory_mb or
// disk_gb. The version is zero if every one works.
func (b *Backend) NeedsVersion(limits bool) (oldest Version, settings string) {
	switch {
	case limits:
		return limitsVersion, "cpus, memory_mb and disk_gb"
	case b.isolated:
		return isolationVersion, "isolated runners"
	}
	return Version{}, ""
}
