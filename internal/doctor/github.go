package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/github"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
	runnerversion "github.com/josegonzalez/actions-runner-vm/internal/runner/version"
)

const (
	slowGitHub = "Check the network, github.api_url and the proxy settings of this user"

	// maxSkew is how far off the clock can be before it is named as a reason. The
	// logins of the app are only valid for a short time.
	maxSkew = 30 * time.Second
)

func (d *doctor) isRepository() bool { return d.cfg.GitHub.Scope.Type == "repository" }

func (d *doctor) gitHubChecks() []check {
	if !d.cfg.GitHub.Configured() {
		return nil
	}
	add := func(name string, needs []string, run func(ctx context.Context) Result) check {
		return check{name: name, needs: needs, slow: slowGitHub, run: func(ctx context.Context) []Result {
			return []Result{run(ctx)}
		}}
	}
	app := []string{"GitHub App"}
	checks := []check{add("GitHub App", nil, d.app), add("permissions", app, d.permissions)}
	if d.isRepository() {
		checks = append(checks, add("repository", app, d.repository), add("public repositories", app, d.publicRepository))
	} else {
		checks = append(checks, add("public repositories", app, d.defaultGroup))
	}
	return append(checks, add("runner version", app, d.runnerVersion))
}

// app checks the private key, and the installation that it gives access to.
func (d *doctor) app(ctx context.Context) Result {
	cfg := d.cfg.GitHub
	owner, repo, isRepo := strings.Cut(cfg.Scope.Name, "/")
	if owner == "" || isRepo != d.isRepository() || isRepo && (repo == "" || strings.Contains(repo, "/")) {
		return problem(fmt.Sprintf("github.scope.name %q does not fit the type %s", cfg.Scope.Name, cfg.Scope.Type),
			"Set it to owner/repo for a repository, or to the name of the organization")
	}
	if cfg.PrivateKey == "" && holdsKey(cfg.PrivateKeyPath) {
		return problem("github.private_key_path has a key instead of a path", saveKey)
	}

	inspector, err := github.NewInspector(cfg, d.quiet)
	if err != nil {
		return d.keyProblem(err)
	}

	installation, err := inspector.Installation(ctx)
	if err != nil {
		text := fmt.Sprintf("failed to read installation %d", cfg.InstallationID)
		refusal, _ := github.AsRefusal(err)
		switch refusal.Status {
		case http.StatusUnauthorized:
			text = fmt.Sprintf("GitHub does not accept the private key for app %d: %s", cfg.AppID, refusal.Message)
			if skew := d.Now().Sub(refusal.Date); !refusal.Date.IsZero() && skew.Abs() > maxSkew {
				return problem(text, fmt.Sprintf("Set the clock of this machine, which differs from GitHub's by %s", skew.Abs().Round(time.Second)))
			}
			return problem(text, "Set github.app_id to the ID of the app that the key belongs to, or generate a new key in the settings of the app")
		case http.StatusNotFound:
			return problem(fmt.Sprintf("app %d has no installation %d", cfg.AppID, cfg.InstallationID),
				"Install the app, and set github.installation_id to the number at the end of the installation's settings URL")
		}
		return d.gitHubError(text, err)
	}
	if installation.Suspended {
		return problem(fmt.Sprintf("the installation on %s is suspended", installation.Account),
			"Unsuspend it in the settings of the installation")
	}
	if !strings.EqualFold(installation.Account, owner) {
		return problem(fmt.Sprintf("installation %d belongs to %s, but the scope is %s", installation.ID, installation.Account, cfg.Scope.Name),
			"Set github.installation_id to the installation of the app on "+d.clean(owner)+", or correct github.scope")
	}
	if !isRepo && installation.IsUser {
		return problem(owner+" is a user and not an organization", "Set github.scope.type to repository, and github.scope.name to owner/repo")
	}
	r := ok("installed on %s", installation.Account)
	r.learned = func() { d.inspector, d.installation = inspector, installation }
	return r
}

const saveKey = "Save the key in a file and set the path of that file"

func (d *doctor) keyProblem(err error) Result {
	path := d.cfg.GitHub.PrivateKeyPath
	inFile := d.cfg.GitHub.PrivateKey == ""
	switch {
	case inFile && !d.isFile(path):
		return problem(hide.NoFile("github.private_key_path"), saveKey)
	case errors.Is(err, github.ErrPrivateKey) && inFile:
		return problem(path+" is not a private key", "Download a new private key in the settings of the app, and save it there unchanged")
	case errors.Is(err, github.ErrPrivateKey):
		return problem("github.private_key is not a private key", "Set it to the whole text of the key file, with its line breaks")
	case errors.Is(err, fs.ErrNotExist):
		return problem("the file of github.private_key_path does not exist: "+path,
			cmp.Or(credentialFix(err), "Correct github.private_key_path. A relative path starts at the directory that arvm is started in"))
	case errors.Is(err, fs.ErrPermission):
		return d.unreadable("github.private_key_path", path, err)
	}
	return problem(err.Error(), "Correct the github section of the configuration. See "+docs+"configuration.md#github")
}

// unreadable describes the file of a setting that this user may not read. The word token
// right before the path would hide it.
func (d *doctor) unreadable(setting, path string, err error) Result {
	text := fmt.Sprintf("%s may not read the file of %s: %s", who(d.Euid()), setting, path)
	if info, err := os.Lstat(path); err == nil && isPlain(info) && uidOf(info) == d.Euid() {
		if command := d.shell("chmod", "u+r", absolute(path)); command != "" {
			return problem(text, "Run: "+command)
		}
	}
	return problem(text, cmp.Or(credentialFix(err), d.otherUser(d.path)))
}

// gitHubError describes an error that is not about the setup of the app.
func (d *doctor) gitHubError(text string, err error) Result {
	refusal, answered := github.AsRefusal(err)
	if !answered {
		return problem(text+": "+err.Error(), slowGitHub)
	}
	if refusal.Message != "" {
		text = fmt.Sprintf("%s: GitHub answered with status %d: %s", text, refusal.Status, refusal.Message)
	} else {
		text = fmt.Sprintf("%s: %v", text, err)
	}
	switch {
	case refusal.Limited:
		return problem(text, "GitHub limits the rate of requests. Try again in an hour")
	case refusal.Status >= 500:
		return problem(text, "Try again later. If it stays, check the status page of GitHub or your GitHub server")
	}
	return problem(text, "Check github.api_url, and the access and permissions of the app in the settings of its installation")
}

// optional is like gitHubError for requests that GitHub Enterprise Server may not
// support.
func (d *doctor) optional(text string, err error) Result {
	refusal, _ := github.AsRefusal(err)
	if refusal.Status == http.StatusNotFound || refusal.Status == http.StatusForbidden {
		return skipped("%s: GitHub answered with status %d", text, refusal.Status)
	}
	return d.gitHubError(text, err)
}

func (d *doctor) permissions(context.Context) Result {
	name, setting, access := "organization self-hosted runners", `the organization permission "Self-hosted runners"`, d.installation.SelfHostedRunners
	if d.isRepository() {
		name, setting, access = "repository administration", `the repository permission "Administration"`, d.installation.Administration
	}
	if access == "write" || access == "admin" {
		return ok("%s: %s", name, access)
	}
	return problem(fmt.Sprintf("%s: %s, needs write", name, cmp.Or(access, "no access")),
		fmt.Sprintf(`Set %s to "Read and write" in the settings of the app. %s then has to accept the new permission in the settings of the installation`,
			setting, d.clean(d.installation.Account)))
}

// repository checks whether the app is installed on the repository of the scope.
// Reading the repository would not show that, since every token can read a public
// one.
func (d *doctor) repository(ctx context.Context) Result {
	name := d.cfg.GitHub.Scope.Name
	installation, err := d.inspector.RepositoryInstallation(ctx)
	if refusal, _ := github.AsRefusal(err); refusal.Status == http.StatusNotFound {
		return problem("the app is not installed on "+name+", or there is no such repository",
			"Correct github.scope.name, or add the repository in the settings of the installation")
	}
	if err != nil {
		return d.gitHubError("failed to read the installation on "+name, err)
	}
	if configured := d.cfg.GitHub.InstallationID; installation.ID != configured {
		return problem(fmt.Sprintf("the installation on %s is %d, not %d", name, installation.ID, configured),
			fmt.Sprintf("Set github.installation_id to %d", installation.ID))
	}
	return ok("installed on %s", name)
}

const publicDocs = "See " + docs + "workflows.md#public-repositories"

func (d *doctor) publicRepository(ctx context.Context) Result {
	name := d.cfg.GitHub.Scope.Name
	public, err := d.inspector.RepositoryIsPublic(ctx)
	if err != nil {
		return d.optional("failed to read "+name, err)
	}
	if !public {
		return ok("%s is not public", name)
	}
	policy, err := d.inspector.ApprovalPolicy(ctx)
	if err != nil {
		return d.optional(name+" is public, but it is unknown which contributors need an approval", err)
	}
	if policy == "all_external_contributors" {
		return warning(name+" is public. All outside contributors need an approval before the workflows of their pull requests run",
			"Read a whole pull request before you approve it, and use a backend with VMs. "+publicDocs)
	}
	return warning(fmt.Sprintf("%s is public, and not all outside contributors need an approval for their pull requests: %s", name, policy),
		`Choose "Require approval for all external contributors" in the settings of the repository, under Actions, General, and use a backend with VMs. `+publicDocs)
}

func (d *doctor) defaultGroup(ctx context.Context) Result {
	public, err := d.inspector.DefaultGroupIsPublic(ctx)
	if err != nil {
		return d.optional("failed to read the default runner group", err)
	}
	if !public {
		return ok("the default runner group does not allow them")
	}
	return warning("the default runner group allows public repositories",
		"Turn that off for the group in the settings of the organization, under Actions, Runner groups. If you need it, require an approval for all external contributors in these repositories and use a backend with VMs. "+publicDocs)
}

func (d *doctor) runnerVersion(ctx context.Context) Result {
	version, fix := runnerversion.Default, "Update arvm"
	if configured := d.cfg.Global.RunnerVersion; configured != "" {
		version, fix = configured, "Set global.runner_version to a newer version, or remove it to use the one of arvm"
	}
	end, err := d.inspector.RunnerVersionEnd(ctx, version)
	if errors.Is(err, github.ErrNoVersionDates) {
		return skipped("GitHub does not say how long it accepts %s", version)
	}
	now, date := d.Now(), end.UTC().Format(time.DateOnly)
	switch {
	case !end.IsZero() && !end.After(now):
		return problem(fmt.Sprintf("GitHub no longer accepts %s since %s", version, date), fix)
	case !end.IsZero() && !end.After(now.Add(github.VersionWarningPeriod)):
		return warning(fmt.Sprintf("GitHub stops accepting %s on %s", version, date), fix)
	case err != nil:
		return d.optional("failed to ask how long GitHub accepts "+version, err)
	case end.IsZero():
		return ok("%s", version)
	}
	return ok("%s, which GitHub accepts until %s", version, date)
}

func (d *doctor) scaleSetChecks() []check {
	if !d.cfg.GitHub.Configured() {
		return nil
	}
	needs := []string{"GitHub App", "permissions"}
	if d.isRepository() {
		needs = append(needs, "repository")
	}
	return []check{{name: "scale sets", needs: needs, slow: slowGitHub, run: d.scaleSets}}
}

func (d *doctor) scaleSets(ctx context.Context) []Result {
	groups := pool.NewManager(d.cfg.Pools, nil, d.quiet).GroupsOf(config.ProviderGitHub)
	sets, err := d.inspector.UnusedScaleSets(ctx, groups)
	if err != nil {
		return []Result{d.gitHubError("arvm cannot use scale sets", err)}
	}
	if len(sets) == 0 {
		return []Result{ok("none is unused")}
	}
	var results []Result
	for _, set := range sets {
		text := fmt.Sprintf("%s with the labels %s: %s", set.Name, strings.Join(set.Labels, ", "), github.UnusedMessage)
		fix := github.UnusedAdvice + cmp.Or(d.command(d.path, "scale-set", "prune"), "arvm scale-set prune")
		if reason := set.InUse(); reason != "" {
			fix += ". That works later, since " + reason + " now"
		}
		results = append(results, warning(text, fix))
	}
	return results
}
