package doctor

import (
	"net"
	"regexp"
	"slices"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/hide"
)

// minSecret is the length from which a part of a secret is hidden. Shorter ones,
// such as the last line of a key, could be a part of any word.
const minSecret = 8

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
	d.addSecret(cfg.Notifications.WebhookURL)
	// What was set by mistake can be anything
	for _, value := range []string{cfg.GitHub.PrivateKeyPath, cfg.API.TLS.CertFile, cfg.API.TLS.KeyFile, cfg.Gitea.TokenPath} {
		if !d.isFile(value) {
			d.addSecret(value)
		}
	}
	for _, p := range cfg.Pools {
		for _, value := range []string{p.Instance.UserData, p.Instance.SetupScript, p.Instance.JobStartedHook, p.Instance.JobCompletedHook} {
			if !d.isFile(value) {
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

// isFile reports whether the value of a setting for the path of a file may be printed.
func (d *doctor) isFile(value string) bool {
	return hide.IsFile(value) && d.clean(value) == value
}

var (
	hostPattern = regexp.MustCompile(`^[A-Za-z0-9_.:%-]{0,255}$`)
	namePattern = regexp.MustCompile(`^[A-Za-z0-9_./-]{0,100}$`)
)

// isAddress is like isFile, for addresses with a port that is a number or known.
func isAddress(value string) bool {
	host, port, err := net.SplitHostPort(value)
	if err != nil || !hostPattern.MatchString(host) {
		return value == ""
	}
	_, err = net.LookupPort("tcp", port)
	return err == nil
}

// isName is like isFile, for names.
func isName(value string) bool { return namePattern.MatchString(value) }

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
		text = strings.ReplaceAll(text, secret, hide.Hidden)
	}
	text = hide.Secrets(text)

	var lines []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	text = strings.ReplaceAll(strings.Join(lines, "; "), ":; ", ": ")
	return strings.ReplaceAll(text, "\t", " ")
}
