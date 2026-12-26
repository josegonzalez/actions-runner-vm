package doctor

import (
	"net"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
)

const hidden = "[hidden]"

// minSecret is the length from which a part of a secret is hidden. Shorter ones,
// such as the last line of a key, could be a part of any word.
const minSecret = 8

var secretPatterns = []struct {
	pattern *regexp.Regexp
	with    string
}{
	{regexp.MustCompile(`-----BEGIN[\s\S]*?(-----END[^-]*-----|$)`), hidden},
	// The tokens of GitHub, and signed ones that start with {" in Base64
	{regexp.MustCompile(`\b(gh[a-z]_|github_pat_|eyJ)[A-Za-z0-9_.=-]{8,}`), hidden},
	{regexp.MustCompile(`\barvm_[0-9a-f]{64}`), hidden},
	{regexp.MustCompile(`(?i)\b(bearer|token|remoteauth)( +|=)[A-Za-z0-9_.=+/-]{16,}`), "$1 " + hidden},
	// Passwords in addresses, and names without one, which can be tokens. SSH needs
	// its user names, and does not take tokens
	{regexp.MustCompile(`(ssh://[^\s/@:"']*):[^\s/@"']*@`), "$1@"},
	{regexp.MustCompile(`\b((?:https?|tcp|unix)://)[^\s/@"']*@`), "$1"},
	{regexp.MustCompile(`(https?://[^\s?"']*)\?[^\s"']*`), "$1"},
}

// addSecret hides a text, and each of its lines, in everything that is printed.
func (d *doctor) addSecret(secret string) {
	for _, line := range append([]string{secret}, strings.Split(secret, "\n")...) {
		if line = strings.TrimSpace(line); len(line) >= minSecret {
			d.secrets = append(d.secrets, line)
		}
	}
}

func (d *doctor) addConfigSecrets(cfg *config.Config) {
	d.addSecret(cfg.GitHub.PrivateKey)
	d.addSecret(cfg.Gitea.Token)
	// What was set by mistake can be anything
	for _, value := range []string{cfg.GitHub.PrivateKeyPath, cfg.API.TLS.CertFile, cfg.API.TLS.KeyFile, cfg.Gitea.TokenPath} {
		if !d.isPath(value) || isGiteaToken(value) {
			d.addSecret(value)
		}
	}
	for _, p := range cfg.Pools {
		for _, value := range []string{p.Instance.UserData, p.Instance.SetupScript} {
			if !d.isPath(value) {
				d.addSecret(value)
			}
		}
	}
	if !isAddress(cfg.API.Listen) {
		d.addSecret(cfg.API.Listen)
	}
	for _, b := range cfg.Backends {
		if runtime := b.Settings["runtime"]; !isName(runtime) {
			d.addSecret(runtime)
		}
	}
}

// maxPath is longer than any path that someone is likely to use.
const maxPath = 400

// isPath reports whether a value looks like a path, and not like the contents of
// the file. Only such a value may be printed. An empty one is fine.
func (d *doctor) isPath(value string) bool {
	return len(value) <= maxPath && !strings.HasPrefix(value, "#") && !strings.Contains(value, ": ") &&
		!strings.ContainsFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) && d.clean(value) == value
}

var (
	hostPattern = regexp.MustCompile(`^[A-Za-z0-9_.:%-]{0,255}$`)
	namePattern = regexp.MustCompile(`^[A-Za-z0-9_./-]{0,100}$`)
)

// isAddress is like isPath, for addresses with a port that is a number or known.
func isAddress(value string) bool {
	host, port, err := net.SplitHostPort(value)
	if err != nil || !hostPattern.MatchString(host) {
		return value == ""
	}
	_, err = net.LookupPort("tcp", port)
	return err == nil
}

// isName is like isPath, for names.
func isName(value string) bool { return namePattern.MatchString(value) }

var giteaTokenPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// isGiteaToken reports whether a path is a token that was given instead of its path.
func isGiteaToken(path string) bool { return giteaTokenPattern.MatchString(path) }

// holdsKey reports whether a path is a key that was given instead of its path.
func holdsKey(path string) bool {
	return strings.Contains(path, "-----BEGIN") || strings.Contains(path, "\n")
}

// clean returns text as one line without secrets and characters that control a
// terminal.
func (d *doctor) clean(text string) string { return d.Printable(d.oneLine(text)) }

// whole returns a text that is already clean without shortening it.
func (d *doctor) whole(text string) string {
	var whole strings.Builder
	for part := range slices.Chunk([]rune(text), 100) {
		whole.WriteString(d.Printable(string(part)))
	}
	return whole.String()
}

func (d *doctor) oneLine(text string) string {
	for _, secret := range d.secrets {
		text = strings.ReplaceAll(text, secret, hidden)
	}
	for _, p := range secretPatterns {
		text = p.pattern.ReplaceAllString(text, p.with)
	}

	var lines []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	text = strings.ReplaceAll(strings.Join(lines, "; "), ":; ", ": ")
	return strings.ReplaceAll(text, "\t", " ")
}
