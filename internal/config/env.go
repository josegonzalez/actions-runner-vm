package config

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

var (
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// printableEnvName matches wrong names that can be printed. Others can be a part of a
	// value, as after a comma in a YAML section in braces.
	printableEnvName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,30}$`)
)

// Names that bash does not take from its environment, or does not pass on as they are.
var bashNames = []string{
	"_", "BASH", "BASHOPTS", "BASHPID", "COMP_WORDBREAKS", "DIRSTACK", "EPOCHREALTIME", "EPOCHSECONDS", "EUID", "FUNCNAME",
	"GROUPS", "HISTCMD", "IFS", "LINENO", "OLDPWD", "OPTERR", "OPTIND", "PIPESTATUS", "PPID", "PWD", "RANDOM", "SECONDS",
	"SHELLOPTS", "SHLVL", "SRANDOM", "UID",
}

// validateEnv checks the variables and hooks of a pool. No error has a value.
func (p PoolConfig) validateEnv() error {
	if p.Provider == ProviderGitea && (p.Instance.JobStartedHook != "" || p.Instance.JobCompletedHook != "") {
		return fmt.Errorf("pool %q must not have instance.job_started_hook or instance.job_completed_hook, since they only work with the provider github", p.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(p.Instance.Env)) {
		if !envName.MatchString(name) {
			shown := " (name not shown)"
			if name == "" || printableEnvName.MatchString(name) {
				shown = fmt.Sprintf(" %q", name)
			}
			return fmt.Errorf("pool %q has the variable%s in instance.env, but a name must have only letters, digits and _, and must not start with a digit", p.Name, shown)
		}
		if reason := reservedEnv(name); reason != "" {
			return fmt.Errorf("pool %q must not have the variable %s in instance.env, since %s", p.Name, name, reason)
		}
		if strings.ContainsAny(p.Instance.Env[name], "\n\x00") {
			return fmt.Errorf("pool %q has a value with a line break or NUL character for the variable %s in instance.env", p.Name, name)
		}
	}
	return nil
}

// reservedEnv returns why a pool cannot set a variable, or an empty text if it can.
func reservedEnv(name string) string {
	switch {
	case name == "ACTIONS_RUNNER_HOOK_JOB_STARTED":
		return "instance.job_started_hook sets it"
	case name == "ACTIONS_RUNNER_HOOK_JOB_COMPLETED":
		return "instance.job_completed_hook sets it"
	case strings.HasPrefix(name, "ACTIONS_RUNNER_HOOK_"):
		return "instance.job_started_hook and instance.job_completed_hook set the hooks"
	case strings.HasPrefix(name, "ACTIONS_RUNNER_INPUT_"), name == "RUNNER_ALLOW_RUNASROOT":
		return "arvm starts the runner with it"
	case slices.Contains([]string{"HOME", "USER", "LOGNAME", "SHELL"}, name):
		return "it belongs to the user that runs the jobs, which instance.user sets"
	case slices.Contains(bashNames, name), strings.HasPrefix(name, "BASH_") && name != "BASH_ENV":
		return "bash sets it itself"
	}
	return ""
}
