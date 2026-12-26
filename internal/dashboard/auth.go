package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf16"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

// SessionCookie is the name of the cookie that holds the signed-in token.
const SessionCookie = "arvm_session"

type tokenKey struct{}

// tokenFrom returns the signed-in token of a request, or nil.
func tokenFrom(r *http.Request) *store.Token {
	t, _ := r.Context().Value(tokenKey{}).(*store.Token)
	return t
}

// decision is what the enforcement table says about a request.
type decision int

const (
	allow decision = iota
	needsSignIn
	forbidden
)

// decide follows the API's modes. Any mode other than none and optional is
// enforced as required.
func decide(mode string, token *store.Token, scope string) decision {
	if scope == ScopePublic {
		return allow
	}
	managesTokens := scope == store.ScopeAdmin
	if token == nil {
		if !managesTokens && (mode == "none" || mode == "optional") {
			return allow
		}
		return needsSignIn
	}
	// The API ignores tokens in none mode, except to manage tokens
	if mode == "none" && !managesTokens {
		return allow
	}
	if token.Allows(scope) {
		return allow
	}
	return forbidden
}

// can reports whether the request may do what scope allows, so that pages
// can hide what it may not.
func (d *Dashboard) can(r *http.Request, scope string) bool {
	return decide(d.deps.Mode(), tokenFrom(r), scope) == allow
}

// refusesHost returns why a request must sign in or use another name for the
// server, or an empty text. Browsers only send the session to the name that it
// was created for.
func (d *Dashboard) refusesHost(r *http.Request) string {
	if tokenFrom(r) != nil {
		return ""
	}
	return d.deps.CheckHost(r)
}

// canRead reports whether the layout, which is also on pages that anyone gets,
// may show the request what needs the read scope.
func (d *Dashboard) canRead(r *http.Request) bool {
	return d.can(r, store.ScopeRead) && d.refusesHost(r) == ""
}

// Authorize checks a request to a dashboard route that needs scope, and
// passes it to next if it is allowed. assets are served without reading the
// session.
func (d *Dashboard) Authorize(w http.ResponseWriter, r *http.Request, scope string, assets bool, next http.Handler) {
	if assets {
		next.ServeHTTP(w, r)
		return
	}
	if r.Method == http.MethodPost && !sameOrigin(r) {
		d.renderError(w, r, http.StatusForbidden, "Not allowed", "This request must come from the dashboard itself.")
		return
	}

	// Also with a session, since browsers send it with requests of another program on the
	// same host. A page would only make more work
	if scope != ScopePublic && FromOtherWebsite(r) {
		http.Error(w, "Requests from other websites are not allowed. Links to this page are.", http.StatusForbidden)
		return
	}

	token, err := d.lookup(w, r)
	if err != nil {
		d.deps.Log.Error().Err(err).Msg("Failed to check API token")
		d.serverError(w, r, "Failed to check the token")
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), tokenKey{}, token))

	switch decide(d.deps.Mode(), token, scope) {
	case needsSignIn:
		if isHTMX(r) {
			w.Header().Set("HX-Redirect", "/signin")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/signin", http.StatusSeeOther)
	case forbidden:
		message := "This token needs the " + scope + " scope"
		if isHTMX(r) {
			setFlashTrigger(w, message)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		d.renderError(w, r, http.StatusForbidden, "Not allowed", message)
	default:
		if scope != ScopePublic {
			if message := d.refusesHost(r); message != "" {
				d.hostError(w, r, message)
				return
			}
		}
		next.ServeHTTP(w, r)
	}
}

// lookup returns the token in the session cookie, or nil. A cookie with an
// unknown, revoked or expired token is cleared.
func (d *Dashboard) lookup(w http.ResponseWriter, r *http.Request) (*store.Token, error) {
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" {
		return nil, nil
	}
	token, err := d.deps.Store.FindToken(c.Value)
	if err != nil {
		return nil, err
	}
	if token == nil {
		http.SetCookie(w, d.sessionCookie("", -1))
		return nil, nil
	}
	if err := d.deps.Store.RecordTokenUse(token); err != nil {
		d.deps.Log.Warn().Err(err).Str("token_id", token.ID).Msg("Failed to save the last use of an API token")
	}
	return token, nil
}

// sessionCookie lasts until the browser closes, unless maxAge is negative,
// which clears it.
func (d *Dashboard) sessionCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{ //nolint:gosec // Secure follows api.tls.enabled, since a browser drops a Secure cookie sent over http://
		Name:     SessionCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   d.deps.TLS(),
		SameSite: http.SameSiteStrictMode,
	}
}

// sameOrigin reports whether a request comes from a page of this server.
func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin"
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return origin == scheme+"://"+r.Host
}

// FromOtherWebsite reports whether a browser sent a request for another website, unless it
// opens a page through a link. Browsers only say so over HTTPS and to loopback addresses.
// Elsewhere, only requests with an Origin header are recognized.
//
// It also reports that for a page that a browser loads in advance, since a website can ask
// for that without a click, and browsers then say that no website is involved. They ask
// again once someone opens the page.
func FromOtherWebsite(r *http.Request) bool {
	if strings.HasPrefix(r.Header.Get("Sec-Purpose"), "prefetch") && r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		return true
	}
	// Go lets all requests pass that only read
	changes := *r
	changes.Method = http.MethodPost
	if new(http.CrossOriginProtection).Check(&changes) == nil {
		return false
	}
	reads := r.Method == http.MethodGet || r.Method == http.MethodHead
	return !reads || r.Header.Get("Sec-Fetch-Mode") != "navigate" || r.Header.Get("Sec-Fetch-Dest") != "document"
}

func isHTMX(r *http.Request) bool {
	return r.Header.Get("HX-Request") == "true"
}

// setFlashTrigger sends an error message that dashboard.js shows, whatever the
// status.
func setFlashTrigger(w http.ResponseWriter, message string) {
	setTrigger(w, message)
}

// setTrigger sends a message as text, or as a Flash with its kind.
func setTrigger(w http.ResponseWriter, message any) {
	b, _ := json.Marshal(map[string]any{"arvm-flash": message})
	// Browsers do not read headers as UTF-8, and names can have any letter
	var header strings.Builder
	for _, unit := range utf16.Encode([]rune(string(b))) {
		if unit < 0x7F {
			header.WriteByte(byte(unit))
		} else {
			fmt.Fprintf(&header, "\\u%04x", unit)
		}
	}
	w.Header().Set("HX-Trigger", header.String())
}
