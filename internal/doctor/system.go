package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/backend"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/cli"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/docker"
	"github.com/josegonzalez/actions-runner-vm/internal/backend/orbstack"
	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/metrics"
	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

func (d *doctor) backendChecks() []check {
	var checks []check
	var orbstacks []config.BackendConfig
	var names []string
	for _, b := range d.cfg.Backends {
		c := check{
			name: backendCheck(b.Name), slow: d.backendFix(b), limit: d.BackendLimit, backend: true,
			run: func(ctx context.Context) []Result { return d.backend(ctx, b) },
		}
		checks = append(checks, c)
		if types.BackendType(b.Type) == types.BackendOrbstack {
			orbstacks, names = append(orbstacks, b), append(names, c.name)
			if b.MinFreeDiskGB > 0 {
				checks = append(checks, check{
					name: "disk of " + c.name, slow: "Run: df -h ~",
					run: func(context.Context) []Result { return []Result{d.backendDisk(b)} },
				})
			}
		}
	}
	if len(orbstacks) > 0 {
		checks = append(checks, check{
			name: "Orbstack version", needs: names, slow: "Run: orb version", limit: d.BackendLimit,
			run: func(ctx context.Context) []Result { return []Result{d.orbstackVersion(ctx, orbstacks)} },
		})
	}
	return checks
}

// backendCheck returns the name of the check of a backend.
func backendCheck(name string) string { return "backend " + name }

// backendDisk compares the free disk space of an Orbstack backend with its
// min_free_disk_gb, as the server does.
func (d *doctor) backendDisk(b config.BackendConfig) Result {
	home, err := d.Home()
	if err != nil {
		return skipped("the home directory is unknown: %v", err)
	}
	free, dir, err := orbstack.FreeDisk(home, d.Free)
	if err != nil {
		return skipped("the free space of %s is unknown: %v", dir, err)
	}
	const gib = 1 << 30
	if free < uint64(b.MinFreeDiskGB)*gib {
		return warning(
			fmt.Sprintf("only %.1f GB free in %s, less than min_free_disk_gb: %d, so arvm creates no runners on it", float64(free)/gib, dir, b.MinFreeDiskGB),
			"Delete files that you do not need, or lower max_runners or instance.disk_gb of its pools",
		)
	}
	return ok("%.1f GB free, at least %d", float64(free)/gib, b.MinFreeDiskGB)
}

func (d *doctor) backend(ctx context.Context, b config.BackendConfig) []Result {
	coordinator, err := backend.NewCoordinator(d.cfg.Backends, metrics.New(), d.quiet)
	if err == nil {
		err = coordinator.Check(ctx, b.Name)
	}
	if err == nil {
		if missing := d.missing(ctx, coordinator, b.Name); len(missing) > 0 {
			return missing
		}
		return []Result{ok("%s", b.Type)}
	}

	text, fix := err.Error(), d.backendFix(b)
	if !isName(b.Settings["runtime"]) {
		text = "settings.runtime is not the name of a runtime"
	}
	var failed *exec.ExitError
	inError := slices.Contains([]types.BackendType{types.BackendIncusVM, types.BackendIncusContainer, types.BackendLXD}, types.BackendType(b.Type))
	if errors.As(err, &failed) && len(failed.Stderr) > 0 && !inError {
		text += ": " + string(failed.Stderr)
	}
	var missing *exec.Error
	if errors.As(err, &missing) {
		fix = fmt.Sprintf("Install %s, or add its directory to the PATH of this command and of the server", d.clean(missing.Name))
	}
	return []Result{problem(text, fix)}
}

// missing looks for the networks and profiles that the pools of a backend use. It is no
// problem of the backend, since its other pools still get runners.
func (d *doctor) missing(ctx context.Context, coordinator *backend.Coordinator, name string) []Result {
	type resource struct {
		setting types.InstanceSetting
		name    string
	}
	var used []resource
	pools := map[resource][]string{}
	add := func(r resource, pool string) {
		if len(pools[r]) == 0 {
			used = append(used, r)
		}
		if !slices.Contains(pools[r], pool) {
			pools[r] = append(pools[r], pool)
		}
	}
	for _, p := range d.cfg.Pools {
		if p.Backend != name {
			continue
		}
		if p.Instance.Network != "" {
			add(resource{types.SettingNetwork, p.Instance.Network}, p.Name)
		}
		for _, profile := range p.Instance.Profiles {
			add(resource{types.SettingProfiles, profile}, p.Name)
		}
	}

	var results []Result
	for _, r := range used {
		if err := coordinator.Find(ctx, name, r.setting, r.name); err != nil {
			setting := string(r.setting)
			if r.setting == types.SettingProfiles {
				setting += " entry"
			}
			results = append(results, warning(fmt.Sprintf("the %s %s of %s cannot be used: %v", setting, r.name, poolNames(pools[r]), err),
				"Create it, or correct the pool. See "+docs+"backends.md#networks-and-profiles"))
		}
	}
	return results
}

// backendFix returns what to do if a backend cannot be used, with a command that
// says why.
func (d *doctor) backendFix(b config.BackendConfig) string {
	var project, remote []string
	if b.Remote != "" {
		remote = []string{b.Remote + ":"}
	}
	if b.Project != "" {
		project = []string{"--project", b.Project}
	}
	var command []string
	needs := "The user that runs the server needs access. See " + docs + "systemd.md#give-the-service-access-to-a-backend"
	switch types.BackendType(b.Type) {
	case types.BackendFirecracker:
		return "Firecracker needs root, KVM and some programs. See " + docs + "firecracker.md#host-requirements"
	case types.BackendOrbstack:
		command, needs = []string{"orb", "version"}, "See "+docs+"orbstack.md"
	case types.BackendDocker:
		command = []string{"docker"}
		if b.Remote != "" {
			command = append(command, "-H", b.Remote)
		}
		command = append(command, "info")
		runtime := b.Settings["runtime"]
		if runtime == "" {
			runtime = docker.DefaultRuntime
		}
		if !isName(runtime) {
			runtime = "the one in settings.runtime"
		}
		needs = fmt.Sprintf("Its runtimes must include %s. %s", runtime, needs)
	case types.BackendLXD:
		command = slices.Concat([]string{"lxc"}, project, []string{"info"}, remote)
	default:
		command = slices.Concat([]string{"incus"}, project, []string{"info"}, remote)
	}
	line := d.shell(command...)
	if line == "" {
		return "Correct the settings of the backend. " + needs
	}
	return "Find the reason with: " + line + ". " + needs
}

// orbstackVersion checks whether Orbstack is new enough for the backends and their
// pools.
func (d *doctor) orbstackVersion(ctx context.Context, backends []config.BackendConfig) Result {
	installed, err := orbstack.InstalledVersion(ctx)
	if err != nil {
		return skipped("%v", err)
	}
	for _, cfg := range backends {
		b, err := orbstack.New(cfg, d.quiet)
		if err != nil {
			return skipped("%v", err)
		}
		limits := slices.ContainsFunc(d.cfg.Pools, func(p config.PoolConfig) bool {
			return p.Backend == cfg.Name && (p.Instance.CPUs > 0 || p.Instance.MemoryMB > 0 || p.Instance.DiskGB > 0)
		})
		if oldest, settings := b.NeedsVersion(limits); installed.Before(oldest) {
			return problem(fmt.Sprintf("%s, but %s of backend %s need %s or later", installed, settings, cfg.Name, oldest),
				"Run: orb update. Without an update, change these settings, see "+docs+"orbstack.md")
		}
	}
	return ok("%s", installed)
}

func (d *doctor) sleepChecks() []check {
	if d.GOOS != "darwin" {
		return nil
	}
	return []check{{name: "sleep", slow: "Run: pmset -g", run: func(ctx context.Context) []Result {
		return []Result{d.sleep(ctx)}
	}}}
}

var (
	sleepPattern = regexp.MustCompile(`(?m)^\s*sleep\s+(\d+)\b`)
	neverSleeps  = regexp.MustCompile(`(?m)^\s*SleepDisabled\s+1\s*$`)
	// caffeinate can also keep only the display or a disk awake
	assertion = regexp.MustCompile(`^\s*pid \d+\((.*?)\): \[.*\] \S+ (\w+) named:`)
	onBehalf  = regexp.MustCompile(`^\s*Details: caffeinate asserting on behalf of '(.*)' \(pid (\d+)\)`)
)

// sleep checks whether this Mac stays awake. What else prevents sleep at the
// moment does not count, since it can end at any time.
func (d *doctor) sleep(ctx context.Context) Result {
	settings, err := cli.Output(ctx, exec.CommandContext(ctx, "pmset", "-g"), cli.ShortAnswer)
	if err != nil {
		return skipped("the settings cannot be read: %v", err)
	}
	if neverSleeps.Match(settings) {
		return ok("this Mac does not sleep")
	}
	match := sleepPattern.FindSubmatch(settings)
	if match == nil {
		return skipped("pmset printed no setting that arvm can read")
	}
	minutes, err := strconv.Atoi(string(match[1]))
	if err != nil {
		return skipped("pmset printed no setting that arvm can read")
	}
	if minutes == 0 {
		return ok("this Mac does not sleep")
	}
	assertions, err := cli.Output(ctx, exec.CommandContext(ctx, "pmset", "-g", "assertions"), cli.ShortAnswer)
	if err == nil && keepsAwake(string(assertions)) {
		return ok("caffeinate keeps this Mac awake for arvm")
	}
	return warning("this Mac sleeps after "+count(minutes, "minute"),
		`Start arvm with "caffeinate -i arvm serve", which keeps the Mac awake while it runs`)
}

// keepsAwake reports whether caffeinate prevents sleep on behalf of arvm. This
// command does not count, since it ends soon.
func keepsAwake(assertions string) bool {
	active := false
	for line := range strings.Lines(assertions) {
		if match := assertion.FindStringSubmatch(line); match != nil {
			active = match[1] == "caffeinate" && (match[2] == "PreventUserIdleSystemSleep" || match[2] == "PreventSystemSleep")
			continue
		}
		match := onBehalf.FindStringSubmatch(line)
		if active && match != nil && path.Base(match[1]) == "arvm" && match[2] != strconv.Itoa(os.Getpid()) {
			return true
		}
	}
	return false
}
