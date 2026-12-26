package hide

import (
	"encoding/pem"
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSecrets(t *testing.T) {
	for text, want := range map[string]string{
		"open ghs_0123456789: failed": "open " + Hidden + ": failed",
		"https://bob:x@host/a?key=x":  "https://host/a",
		"/etc/arvm/setup.sh":          "/etc/arvm/setup.sh",
	} {
		if got := Secrets(text); got != want {
			t.Errorf("Expected %q, got %q", want, got)
		}
	}
}

func TestIsPath(t *testing.T) {
	token := strings.Repeat("0123456789", 4)
	for value, want := range map[string]bool{
		"":                         true,
		"/etc/arvm/my setup.sh":    true,
		"setup.sh":                 true,
		"/etc/" + token:            true,
		token:                      false,
		token + "\n":               false,
		"#!/bin/sh":                false,
		"password: x":              false,
		"a\nb":                     false,
		"ghp_0123456789":           false,
		"https://user@example.com": false,
		strings.Repeat("a", 401):   false,
	} {
		if got := IsPath(value); got != want {
			t.Errorf("Expected %t for %q, got %t", want, value, got)
		}
	}
}

// Logs can have JSON, with scripts and addresses in it.
func TestSecrets_JSON(t *testing.T) {
	made := strings.Repeat("MadeUp0", 5)
	hex := strings.Repeat("0123abcd", 8)
	for text, want := range map[string]string{
		`"run": "curl -H 'X: ghp_` + made + `'\ndate"`:     `"run": "curl -H 'X: ` + Hidden + `'\ndate"`,
		`"a\nghp_` + made + `\nb"`:                         `"a\n` + Hidden + `\nb"`,
		`"\u0022gho_` + made + `\u0022"`:                   `"\u0022` + Hidden + `\u0022"`,
		"ghs_1_" + made + ".a-b." + made + " x":            Hidden + " x",
		"(github_pat_" + made + "_" + made + ")":           "(" + Hidden + ")",
		`"\nMY_TOKEN=` + made + `\n"`:                      `"\nMY_TOKEN=` + Hidden + `\n"`,
		`"x\narvm_` + hex + `"`:                            `"x\n` + Hidden + `"`,
		`"\nhttps://bob:made@host/a@v1", "b": 1`:           `"\nhttps://host/a@v1", "b": 1`,
		`"https:\/\/bob:made\"up@host\/a\/b@v1"`:           `"https:\/\/host\/a\/b@v1"`,
		`"https:\/\/host\/a?sig=made%2Fup&se=1", "b": "c"`: `"https:\/\/host\/a", "b": "c"`,
		`"curl \"https://host/a?b=<c>'d\"e&f=1\" -o x"`:    `"curl \"https://host/a -o x"`,
		`"c:\\", "https://host/?a\\", "b": 1`:              `"c:\\", "https://host/", "b": 1`,
		`"https:\/\/host\/a\/b@v1"`:                        `"https:\/\/host\/a\/b@v1"`,
		"HTTPS://host/a?b=1#c d?":                          "HTTPS://host/a d?",
		`https://host/a?b\`:                                "https://host/a",
		"https://host/a/b@v1 what?":                        "https://host/a/b@v1 what?",
		"laughs_and_giggles, high_score_of_all?":           "laughs_and_giggles, high_score_of_all?",
	} {
		if got := Secrets(text); got != want {
			t.Errorf("Expected %q for %q, got %q", want, text, got)
		}
	}
}

func TestSecrets_Names(t *testing.T) {
	for text, want := range map[string]string{
		`"token":"x"`:                         `"token":"` + Hidden + `"`,
		`\"token\": \"x1\", \"b\": 1`:         `\"token\": \"` + Hidden + `\", \"b\": 1`,
		"token: 0123456789ab":                 "token: " + Hidden,
		"password: correcthorsebatterystaple": "password: " + Hidden,
		"GITEA_TOKEN=x\\nmake":                "GITEA_TOKEN=" + Hidden + "\\nmake",
		"password=x&b, next":                  "password=" + Hidden + " next",
		"DB_PASSWORD='x y'":                   "DB_PASSWORD='" + Hidden + "'",
		"login --token abcdefgh1 --name me":   "login --token " + Hidden + " --name me",
		"--registry-password=x api_key=y":     "--registry-password=" + Hidden + " api_key=" + Hidden,
		"-H 'Authorization: Basic Ym9iOng='":  "-H 'Authorization: Basic " + Hidden + "'",
		`"authorization":"token abcdef"`:      `"authorization":"token ` + Hidden + `"`,

		`"password": "x \"y\" z", "b": 1`:                     `"password": "` + Hidden + `", "b": 1`,
		`"run": "TOKEN=\"x \\\"y\\\" z\" make", "b"`:          `"run": "TOKEN=\"` + Hidden + `\" make", "b"`,
		`"password": "c:\\", "b": "d"`:                        `"password": "` + Hidden + `", "b": "d"`,
		`"password":"$ecret!","token":"<x"`:                   `"password":"` + Hidden + `","token":"` + Hidden + `"`,
		"PASSWORD='x y\nmake\n":                               "PASSWORD='" + Hidden + "\nmake\n",
		`"run": "PASSWORD='x y\nmake"`:                        `"run": "PASSWORD='` + Hidden + `\nmake"`,
		`password=a'b"c d`:                                    `password=` + Hidden + `"c d`,
		`password=a\"b c`:                                     "password=" + Hidden + " c",
		`password=a\$b\&c d`:                                  "password=" + Hidden + " d",
		"--passwd abcdefg1 --token abcdef1":                   "--passwd " + Hidden + " --token abcdef1",
		"api-key=a apikey=b api_key=c":                        "api-key=" + Hidden + " apikey=" + Hidden + " api_key=" + Hidden,
		"aws_secret_access_key = 0123456789abcde":             "aws_secret_access_key = " + Hidden,
		"\x1b[32mBearer 0123456789abcdef \x1b[0meyJhbGci0123": "\x1b[32mBearer " + Hidden + " \x1b[0m" + Hidden,
		"xghp_0123456789ABCDEFGHIJ xghp_0123456789":           "x" + Hidden + " xghp_0123456789",
		"https://token=x@host/a b":                            "https://" + Hidden + " b",
		"%2Fghp_0123456789 a":                                 "%2F" + Hidden + " a",
		`{token=abc,'password':'hunter2hunter2'}`:             `{token=` + Hidden + `':'` + Hidden + `'}`,
		`{token=abc,\"password\":\"hunter2hunter2\"}`:         `{token=` + Hidden + `\":\"` + Hidden + `\"}`,
		`TOKEN: abcdefgh1\\nPASSWORD: hunter2hunter2`:         `TOKEN: ` + Hidden + ` ` + Hidden,
		"token=$T&password=SECRET1 token=${T}&password=S":     "token=$T&password=" + Hidden + " token=${T}&password=" + Hidden,
		"token: x,password=SECRET":                            "token: x,password=" + Hidden,
		`"password": ", x", 'token' = ') y'`:                  `"password": "` + Hidden + `", 'token' = '` + Hidden + `'`,
		"secret_key=x passphrase=y AccountKey=z=":             "secret_key=" + Hidden + " passphrase=" + Hidden + " AccountKey=" + Hidden,
		"token=/9j4AAQSkZJRgABAQEAYABgAAD2wBDAAg":             "token=" + Hidden,
		"password=/9j4AAQSkZJRgABAQEAYABgAAD2wBDAAg":          "password=" + Hidden,
		"--" + strings.Repeat("a", 30) + "-token abcdefgh1":   "--" + strings.Repeat("a", 30) + "-token " + Hidden,

		// Values that start like what follows a quote at the end of a text
		`password=" x y" b`:                       `password="` + Hidden + `" b`,
		`password: ",x" token=';y' secret=")z"`:   `password: "` + Hidden + `" token='` + Hidden + `' secret="` + Hidden + `"`,
		`echo "a" && PASSWORD="]x" make`:          `echo "a" && PASSWORD="` + Hidden + `" make`,
		"echo \"a\npassword=\"}x\" b":             "echo \"a\npassword=\"" + Hidden + "\" b",
		`"run": "PASSWORD=\" x\" make", "b": "c"`: `"run": "PASSWORD=\"` + Hidden + `\" make", "b": "c"`,

		"it's\rpassword=' x y' b": "it's\rpassword='" + Hidden + "' b",
		// The quote ends a text after all, and a secret follows
		`don't stop; grep 'password=' f; TOKEN="it's secret" make`:      `don't stop; grep 'password='` + Hidden + `" make`,
		`it's; grep 'token: ' f; --password "it's secret" --name a`:     `it's; grep 'token: '` + Hidden + `" --name a`,
		`5" disk; grep "password=" f; API_KEY='a "quoted" secret' make`: `5" disk; grep "password="` + Hidden + `' make`,

		// A part that is replaced, joined with a longer one that is only removed
		`password=ahttps://host/?b='" c`:                    `password=` + Hidden + `" c`,
		"bearer 0123456789abcdeftoken 0123456789abcdef-x y": "bearer " + Hidden + " y",
		"token 0123456789abcdefbearer 0123456789abcdef-x y": "token " + Hidden + " y",
	} {
		if got := Secrets(text); got != want {
			t.Errorf("Expected %q for %q, got %q", want, text, got)
		}
	}
}

func TestSecrets_Addresses(t *testing.T) {
	for text, want := range map[string]string{
		"https://bob:p@ss@host/a@v1":                 "https://host/a@v1",
		"HTTPS://bob:pa/ss@host/a@v1":                "HTTPS://host/a@v1",
		"https://bob:1/2x@host/a":                    "https://bob:1/2x@host/a", // Like a port and a path
		"socks5://bob:x@proxy:1080":                  "socks5://bob@proxy:1080",
		"postgres://bob:x/y@db:5432/arvm":            "postgres://bob@db:5432/arvm",
		"ssh://bob:x@host, git clone ssh://git@host": "ssh://bob@host, git clone ssh://git@host",
		"rediss://:12345@db/0 amqp://bob:p@ss@mq":    "rediss://@db/0 amqp://bob@mq",
		"https://host/a#access_token=x&b=1 c":        "https://host/a c",
		"https://host/a#b/?token=x c":                "https://host/a c",
		"mongodb+srv://bob:x@db/arvm":                "mongodb+srv://bob@db/arvm",
		"https://[::1]:8080/a@v1 ssh://[::1]:22/a@b": "https://[::1]:8080/a@v1 ssh://[::1]:22/a@b",
		"https://bob:x@[::1]:8080/a":                 "https://[::1]:8080/a",
		`https://host/a\?b=c d`:                      `https://host/a\ d`,
	} {
		if got := Secrets(text); got != want {
			t.Errorf("Expected %q for %q, got %q", want, text, got)
		}
	}
}

func TestSecrets_Keys(t *testing.T) {
	lines := strings.Repeat(strings.Repeat("MadeUp0/", 8)+"\n", 3)
	long := strings.Repeat("Started the job, done\n", 1000)
	key := "-----BEGIN RSA PRIVATE KEY-----\n" + lines + "Zz0=\n-----END RSA PRIVATE KEY-----"
	for text, want := range map[string]string{
		"a\n" + key + "\nb": "a\n" + Hidden + "\nb",
		`"` + strings.ReplaceAll(key, "\n", `\n`) + `\nb"`:                                      `"` + Hidden + `\nb"`,
		strings.Replace(key, "\n", "\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00\n\n", 1): Hidden,
		"-----BEGIN PRIVATE KEY-----\n" + lines + "[date] next":                                 Hidden + "\n[date] next",
		"the end is\n" + lines + "Zz0=\n-----END PRIVATE KEY-----\nb":                           "the end is\n" + Hidden + "\nb",
		"grep '-----BEGIN KEY-----' a; make --all; grep '-----END KEY-----' b":                  "grep '" + Hidden + "' b",
		// Without the word, what is between the marks must look like a key
		"-----BEGINRSAPRIVATEKEY-----\nMadeUp\n-----END-----\n-----END A----- b":             Hidden + " b",
		"-----BEGIN A-----\nMadeUp\n-----END KEY----- b":                                     Hidden + " b",
		"-----BEGIN PGP MESSAGE-----\n\n" + lines + "-----END PGP MESSAGE----- b":            Hidden + " b",
		"-----BEGINNING OF LOG-----\n[date] " + lines + "Zz0=\n-----ENDING----- b":           Hidden + " b",
		"-----BEGINNING OF LOG-----\n" + key + "\n-----ENDING----- b":                        Hidden + "\n-----ENDING----- b",
		"grep '-----BEGIN A-----' a; make --all":                                             "grep '" + Hidden + "' a; make --all",
		"make --all; grep '-----END A-----' b":                                               "make --all; grep '-----END A-----' b",
		`grep -q -- "-----BEGIN" a && make && grep -- "-----END" b`:                          `grep -q -- "-----BEGIN" a && make && grep -- "-----END" b`,
		`"` + strings.ReplaceAll(strings.ReplaceAll(key, "/", `\/`), "\n", `\\n`) + `\\nb"`:  `"` + Hidden + `\\nb"`,
		strings.TrimSuffix(key, "Zz0=\n-----END RSA PRIVATE KEY-----") + "next line":         Hidden + "\nnext line",
		"\"" + strings.ReplaceAll(key, "\n", " ") + "\" b":                                   "\"" + Hidden + "\" b",
		"-----BEGIN A-----\n" + strings.Repeat("a", 41) + "\n-----END A----- b":              Hidden + " b",
		"-----BEGIN A-----\n" + strings.Repeat(`aaaa\/%2B\u003d`, 6) + "\n-----END A----- b": Hidden + " b",
		// Marks that do not belong together
		"-----BEGIN A-----\n" + lines + long + "-----END A-----":                Hidden + "\n" + long + "-----END A-----",
		long + lines + "-----END A-----\nb":                                     long + Hidden + "\nb",
		"-----BEGIN KEY-----\n" + long[:16<<10-1] + "-----END KEY----- b":       Hidden + " b",
		"-----BEGIN A-----\n" + strings.Repeat(lines, 90) + "-----END A----- b": Hidden + " b",
	} {
		if got := Secrets(text); got != want {
			t.Errorf("Expected %q for %q, got %q", want, text, got)
		}
	}
}

// The marks of OpenVPN have small letters and hyphens, and its lines are short.
func TestSecrets_StaticKeys(t *testing.T) {
	line := strings.Repeat("0a1b2c3d", 4)
	lines := strings.Repeat(line+"\n", 16)
	for _, label := range []string{
		"OpenVPN Static key V1", "OpenVPN Static Key V1", "Static Key", "OpenVPN tls-crypt-v2 client key", "OpenVPN tls-crypt-v2 server key",
	} {
		begin, end := "-----BEGIN "+label+"-----\n", "-----END "+label+"-----"
		for name, key := range map[string]string{
			"complete": begin + lines + end, "without an end": begin + lines, "without a start": lines + end, "cut in a line": begin + lines[:100],
			"without spaces": strings.ReplaceAll(begin+lines+end, " ", ""), "encoded spaces": strings.ReplaceAll(begin+lines+end, " ", "%20"),
			"code for spaces": strings.ReplaceAll(begin+lines+end, " ", `\u0020`),
		} {
			for _, text := range []string{
				"a\n" + key + "\nb", strings.ReplaceAll("a\n"+key+"\nb", "\n", `\n`), strings.ReplaceAll("a\n"+key+"\nb", "\n", "\r\n"),
				"-----BEGIN LOG-----\n" + key + "\n-----END LOG-----", "-----BEGINNING OF LOG-----\n" + key + "\n-----ENDING-----", "-----BEGIN log-----\n" + key + "\n-----END log-----",
			} {
				if got := Secrets(text); strings.Contains(got, line[:8]) {
					t.Errorf("%s, %s: expected nothing of the key in %q, got %q", label, name, text, got)
				}
			}
		}
	}
}

// The lines of a key can have more around them, and one of the marks can be missing.
func TestSecrets_DecoratedKeys(t *testing.T) {
	random := rand.NewChaCha8([32]byte{1})
	line := regexp.MustCompile(`(?m)^(.+)$`)
	each := func(with string) func(string) string {
		return func(key string) string { return line.ReplaceAllString(key, with) }
	}
	breaks := func(with string) func(string) string {
		return func(key string) string { return strings.ReplaceAll(key, "\n", with) }
	}
	mark := regexp.MustCompile(`-----(?:BEGIN|END)[^-]*-----`)
	marks := func(space string) func(string) string {
		return func(key string) string {
			return mark.ReplaceAllStringFunc(key, func(m string) string { return strings.ReplaceAll(m, " ", space) })
		}
	}
	shown := regexp.MustCompile(`[A-Za-z0-9+/]{12}`)
	for _, block := range []pem.Block{
		{Type: "RSA PRIVATE KEY", Bytes: make([]byte, 609)},
		{Type: "RSA PRIVATE KEY", Bytes: make([]byte, 320), Headers: map[string]string{"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-128-CBC,00"}},
		{Type: "PRIVATE KEY", Bytes: make([]byte, 48)},
		{Type: "PRIVATE KEY", Bytes: make([]byte, 340)},
		{Type: "ENCRYPTED PRIVATE KEY", Bytes: make([]byte, 200)},
		{Type: "EC PRIVATE KEY", Bytes: make([]byte, 121)},
		{Type: "OPENSSH PRIVATE KEY", Bytes: make([]byte, 387)},
	} {
		_, _ = random.Read(block.Bytes)
		key := string(pem.EncodeToMemory(&block))
		for name, decorate := range map[string]func(string) string{
			"nothing":         func(key string) string { return key },
			"color after":     each("$1\x1b[0m"),
			"color around":    each("\x1b[36;1m$1\x1b[0m"),
			"question mark":   each("$1?"),
			"the time":        each("2026-12-25T10:00:00.0000000Z $1"),
			"carriage return": breaks("\r\n"),
			"spaces":          breaks(" "),
			"JSON":            breaks(`\n`),
			"JSON twice":      breaks(`\\n`),
			"code in JSON":    breaks(`\\u000a`),
			"color in JSON":   breaks(`\u001b[0m\n`),
			"JSON array":      each(`  "$1",`),
			"joined strings":  each(`"$1\n" +`),
			"escaped slash":   func(key string) string { return breaks(`\n`)(strings.ReplaceAll(key, "/", `\/`)) },
			"codes": func(key string) string {
				return breaks(`\n`)(strings.NewReplacer("+", `\u002b`, "=", `\u003D`).Replace(key))
			},
			"plus in marks":    marks("+"),
			"percent in marks": marks("%20"),
			"code in marks":    marks(`\u0020`),
			"percent": func(key string) string {
				return strings.NewReplacer("+", "%2B", "=", "%3d", "\n", "%0a").Replace(key)
			},
		} {
			text := decorate(key)
			end := strings.Index(text, "-----END")
			for part, text := range map[string]string{"complete": text, "without an end": text[:end], "without a start": text[mark.FindStringIndex(text)[1]:]} {
				if got := Secrets("a " + text); shown.MatchString(strings.ReplaceAll(got, "-----END "+block.Type, "")) {
					t.Errorf("%s with %s, %s: expected nothing of the key, got %q", block.Type, name, part, got)
				}
			}
		}
	}
}

// oldPatterns were used before for the logs of runners and for the output of doctor. The
// last one is what is still hidden of a key without an end, of which all that follows was.
var oldPatterns = map[string]string{
	`(?:gh[opusr]|github_pat)_[A-Za-z0-9._-]+`:                    "",
	`(?i)(https?://[^\s"<>?]*\?)[^\s"<>]+`:                        "$1",
	`-----BEGIN[\s\S]*?-----END[^-]*-----`:                        "",
	`\b(gh[a-z]_|github_pat_|eyJ)[A-Za-z0-9_.=-]{8,}`:             "",
	`\barvm_[0-9a-f]{64}`:                                         "",
	`(?i)\b(bearer|token|remoteauth)( +|=)[A-Za-z0-9_.=+/-]{16,}`: "",
	`(ssh://[^\s/@:"']*):[^\s/@"']*@`:                             "$1",
	`\b((?:https?|tcp|unix)://)[^\s/@"']*@`:                       "$1",
	`(https?://[^\s?"']*)\?[^\s"']*`:                              "$1",
	`-----BEGIN A-----\n[0-9a-f]+`:                                "",
}

// What was hidden before must still be hidden, whatever is around it.
func TestSecrets_NothingLost(t *testing.T) {
	key := strings.Repeat("0123456789abcdef", 4)
	for _, text := range []string{
		"\x1b[32mghp_" + key, `"\u001b[32mghp_` + key + `"`, "%0Aghp_" + key, "TOKEN%3Dghp_" + key, "xghp_" + key,
		"ghs_1_" + key, "xgithub_pat_" + key[:22] + "_" + key,
	} {
		if got := Secrets(text); strings.Contains(got, key[:12]) {
			t.Errorf("Expected no token of %q, got %q", text, got)
		}
	}

	var patterns []*regexp.Regexp
	var with []string
	for pattern, w := range oldPatterns {
		patterns, with = append(patterns, regexp.MustCompile(pattern)), append(with, w)
	}
	around := []string{
		"", " ", "\n", `"`, `\"`, `'`, `\n`, `\\n`, `\u001b[32m`, "\x1b[1;32m", "%0A", "%3D", "x", "1", "_", "-", ".", ":", "=", "?", "#", "&", "/", `\/`,
		`\`, "@", "<", "[", "{", "(", "$", "%", ",", "token", "password=", `"secret": "`, "token: ", "--token ", "https://host/a", "https://bob@", "ssh://", "ghp_",
		"PublicKeyToken=", "-----END A-----", " next line",
	}
	starts := []string{
		"ghp_", "ghs_", "github_pat_", "ghs_1_", "eyJ", "arvm_", "bearer ", "token=", "RemoteAuth ", "https://host/a?b=", "HTTPS://host/?", `https://host/a\?b=`,
		"https://bob:", "https://", "tcp://", "ssh://bob:", "-----BEGIN A-----\n",
	}
	r := rand.New(rand.NewPCG(1, 2))
	pick := func(from []string) string { return from[r.IntN(len(from))] }
	compared := 0
	random := rand.NewChaCha8([32]byte{2})
	for range 1_000 {
		text := ""
		var secrets []string
		for range 1 + r.IntN(6) {
			secret := ""
			for range 4 {
				secret += fmt.Sprintf("%016x", r.Uint64())
			}
			secrets = append(secrets, secret)
			text += pick(around) + pick(around) + pick(starts) + secret + pick(around) + pick(around)
			switch r.IntN(8) {
			case 0, 1, 2:
				text += "@host/"
			case 3:
				block := pem.Block{Type: "PRIVATE KEY", Bytes: make([]byte, 60)}
				_, _ = random.Read(block.Bytes)
				key := string(pem.EncodeToMemory(&block))
				secrets = append(secrets, strings.Split(key, "\n")[1])
				text += strings.ReplaceAll(key, "\n", pick([]string{"\n", `\n`, "\x1b[0m\n", "?\n", `",` + "\n" + `"`}))
			}
		}
		got := Secrets(text)
		for _, secret := range secrets {
			shown := func(text string) bool {
				return strings.Contains(text, secret[:12]) || strings.Contains(text, secret[52:])
			}
			before := false
			for i, p := range patterns {
				before = before || !shown(p.ReplaceAllString(text, with[i]))
			}
			if !before {
				continue
			}
			compared++
			if shown(got) {
				t.Fatalf("Expected no %s of %q, got %q", secret, text, got)
			}
		}
	}
	if compared < 2_500 {
		t.Errorf("Expected more texts with something that was hidden, got %d", compared)
	}
}

// A log that hides too much is no help.
func TestSecrets_Readable(t *testing.T) {
	for _, text := range []string{
		"[2026-12-25 10:00:00Z INFO JobDispatcher] Successfully renew job request 5, job is valid till 12/25/2026 10:10:00",
		"[2026-12-25 10:00:00Z ERR  Runner] System.IO.IOException: No space left on device : '/home/runner/_diag/Worker_1.log'",
		"token: missing, password: required, secret: inherit",
		"The token expired. The registration token is not valid, the password was wrong",
		"Renewed the token 2026-12-25T10:00 for the job",
		"id-token: write, persist-token: false, isSecret: true",
		`"id-token":"write","token":null,"isSecret":true},"token":"***"},"secret":{"value":"***"}`,
		`"with": {"token": "${{ secrets.DEPLOY }}"}, PASSWORD=$PASSWORD TOKEN="$(cat token)" --token "$TOKEN"`,
		"if token == nil || token != other { token := read() }",
		"token = getToken()",
		"--token-file /etc/arvm/token --config a.yaml, gitea.token_path: /etc/arvm/gitea-token",
		"uses: actions/checkout@v4, docker://alpine:3.8@sha256:0123456789abcdef",
		"https://host:8080/a@v1 https://github.com/a/b/blob/main/docs/configuration.md#storage",
		"commit 0123456789abcdef0123456789abcdef01234567 by bob@example.com",
		"-----BEGIN and -----END are the marks",
		"/var/lib/arvm_production/tokens/state.db",
		"System.Runtime, Version=8.0.0.0, Culture=neutral, PublicKeyToken=b03f5f7f11d50a3a",
		`password=/etc/arvm/gitea-password --token ./pw1 token=/run/token, "secret": "~/.config/a", token: /var/lib/arvm/token1`,
		`PASSWORD="$PASSWORD" TOKEN="${TOKEN:-none}" API_KEY='$(cat key)' SECRET="%SECRET%"`,
		"--" + strings.Repeat("a", 60) + "-token abcdefgh1",
		`grep "password=" a.txt && echo "done"`,
		`echo "Password:" && read x && make all`,
		`"echo \"token:\"\nmake\necho \"b\""`,
		`grep "password=" a.txt; grep "token=" b.txt; grep "secret=" c.txt`,
		strings.Repeat("a", 41) + " -----BEGIN LOG-----\nStarted\n-----END LOG----- " + strings.Repeat("a", 41),
		"-----BEGIN log-----\nStarted the job, done\n-----END log-----\n-----Ending of Log-----",
		`echo "a" 'b' && grep "my password=" a.txt; grep 'token=' "b"`,
		"password=%PASSWORD% token=*** secret=%TOKEN%-x",
		"-----BEGINNING OF LOG-----\nChecked out 0123456789abcdef0123456789abcdef01234567 in /home/runner/work/arvm/arvm\n-----ENDING-----",
		"-----BEGIN LOG-----\nStarted the job, done\n-----END LOG-----",
	} {
		if got := Secrets(text); got != text {
			t.Errorf("Expected %q to stay, got %q", text, got)
		}
	}
}

// A wider pattern for texts must not make a path count as a secret.
func TestIsPath_Names(t *testing.T) {
	for _, path := range []string{"/etc/password=x/a", "/etc/arvm/token/api_key=1", "/srv/ssh:/a@b"} {
		if !IsPath(path) {
			t.Errorf("Expected %q to be a path", path)
		}
	}
}

// The time grows only with the length of the text, also for one that is made to be slow.
func TestSecrets_Fast(t *testing.T) {
	took := func(text [2]string, size int) time.Duration {
		full := (text[0] + strings.Repeat(text[1], size))[:size]
		begin := processorTime(t)
		Secrets(full)
		return processorTime(t) - begin
	}
	for _, text := range [][2]string{
		{"", `\n`}, {"", "_"}, {"", "ghp_"}, {"", "token="}, {"", "--token "}, {"--", "a"}, {"", "https://a?"}, {"", `https:\/\/a@`},
		{"", "ssh://a:b/"}, {"https://a?", `\\`}, {"ssh://a:", "a"}, {"", "-----END A-----"}, {"-----BEGIN A-----", "-a"}, {"", "aaaaaaaaaaaaaaaaaaaa\\n"},
		{"", "token='$"}, {"", `token=\\"$`}, {"", "https://a\\"}, {"x -----BEGIN A-----", "\nx aaaaaaaaaaaaaaaaaaaaaa"}, {"", "-----BEGIN A----- a "}, {"x -----BEGIN A-----", " aaaaaaaaaaaaaaaaaaaaaa"},
		{" -----BEGIN A-----\n", " \n"}, {"\t-----BEGIN A-----\n", "\t\n"}, {strings.Repeat(" ", 1500) + "-----BEGIN A-----", "\n" + strings.Repeat(" ", 1500)},
		{"", "-----BEGIN A-----\n"}, {"", "-----BEGIN A-----\na "}, {"", "aaaaaaaaaaaaaaaaaaaaaa -----END A-----"}, {"", "token=$"}, {"", "token=$T&"}, {"", "token: a,"}, {"", "token=/"},
		{"token='${", ` token="${}"`}, {"", `token="`}, {"", "token"}, {"token", " "}, {"token=", `\`}, {"", `token=\`}, {"", "token=;"}, {"", "password=read;"},
		{"", `token=" `}, {`"`, `token=" `}, {"", `'token=" `}, {"", "-----BEGIN A-----aaaa -----END A-----"},
		{"", "-----BEGIN a key "}, {"-----BEGIN ", "key"}, {"", "-----BEGIN a key-----\naaaaaaaaaaaaaaaaaaaaaa "}, {"'", `token=' "`}, {"", `token=' token=" `},
	} {
		// Four times the length may take more than four times as long, since package regexp
		// is faster with short texts, but not the 16 times of a search that starts again
		short, long := took(text, 4<<10), took(text, 16<<10)
		if long > 10*short+2*time.Second {
			t.Errorf("Expected a short time for %.40q and repeated %.40q, took %s and %s for four times the length", text[0], text[1], short, long)
		}
	}
}

// processorTime returns the time that the tests have used, which other programs do not
// change.
func processorTime(t *testing.T) time.Duration {
	t.Helper()
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		t.Fatal(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}
