package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/josegonzalez/actions-runner-vm/internal/store"
)

const disablePath = "/api/v1/pools/test-pool/disable"

func withHost(host string) option { return func(r *http.Request) { r.Host = host } }

func withToken(secret string) option { return withHeader("Authorization", "Bearer "+secret) }

// request makes an API request from outside a browser.
func request(srv *Server, method, path string, options ...option) *httptest.ResponseRecorder {
	r := newRequest(method, path, nil)
	for _, o := range options {
		o(r)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	return w
}

func setupOrigin(t *testing.T, mode string) (*Server, *store.Store) {
	t.Helper()
	srv, s := setupTestServer(t)
	t.Cleanup(func() { _ = s.Close() })
	srv.cfg.Auth.Mode = mode
	return srv, s
}

func checkEnabled(t *testing.T, srv *Server, want bool) {
	t.Helper()
	if got := srv.poolMgr.Get("test-pool").Enabled; got != want {
		t.Errorf("Expected enabled to be %v, got %v", want, got)
	}
}

// The checks are only for requests that are accepted without a token.
func TestOrigin_WhichRequests(t *testing.T) {
	srv, s := setupOrigin(t, "optional")
	_, write := createToken(t, s, store.ScopeWrite)
	_, admin := createToken(t, s, store.ScopeAdmin)
	host := withHost("runner-host")
	website := withHeader("Sec-Fetch-Site", "cross-site")

	checkStatus(t, request(srv, http.MethodPost, disablePath, host, website, withToken(write)), http.StatusNoContent, "")
	checkEnabled(t, srv, false)
	checkError(t, request(srv, http.MethodPost, disablePath, host, withToken("unknown")), http.StatusUnauthorized)
	checkError(t, request(srv, http.MethodGet, "/api/v1/tokens", host), http.StatusUnauthorized)
	checkStatus(t, request(srv, http.MethodGet, "/health", host), http.StatusOK, "")

	if err := srv.poolMgr.Enable("test-pool"); err != nil {
		t.Fatal(err)
	}
	srv.cfg.Auth.Mode = "none"
	checkError(t, request(srv, http.MethodPost, disablePath, host, withToken(write)), http.StatusForbidden)
	checkEnabled(t, srv, true)
	checkStatus(t, request(srv, http.MethodGet, "/api/v1/tokens", host, withToken(admin)), http.StatusOK, "")
	checkStatus(t, request(srv, http.MethodGet, "/health", host), http.StatusOK, "")

	srv.cfg.Auth.Mode = "required"
	checkError(t, request(srv, http.MethodGet, "/api/v1/runners", host), http.StatusUnauthorized)
}

func TestOrigin_OtherWebsites(t *testing.T) {
	origin := withHeader("Origin", "https://example.com")
	crossSite := withHeader("Sec-Fetch-Site", "cross-site")

	for _, mode := range []string{"optional", "none"} {
		for _, tls := range []bool{false, true} {
			srv, _ := setupOrigin(t, mode)
			srv.cfg.TLS.Enabled = tls

			checkError(t, request(srv, http.MethodPost, disablePath, origin, crossSite), http.StatusForbidden)
			checkError(t, request(srv, http.MethodPost, disablePath, origin), http.StatusForbidden)
			checkError(t, request(srv, http.MethodDelete, "/api/v1/runners/r1", origin), http.StatusForbidden)
			checkEnabled(t, srv, true)

			checkError(t, request(srv, http.MethodGet, "/api/v1/runners", origin, crossSite), http.StatusForbidden)
			checkStatus(t, request(srv, http.MethodPost, disablePath), http.StatusNoContent, "")
			checkEnabled(t, srv, false)
		}
	}
}

// The headers are those that Chromium sends.
func TestOrigin_Reading(t *testing.T) {
	fetch := func(site, mode, dest string) []option {
		return []option{withHeader("Sec-Fetch-Site", site), withHeader("Sec-Fetch-Mode", mode), withHeader("Sec-Fetch-Dest", dest)}
	}
	type request struct {
		headers []option
		allowed bool
	}
	requests := map[string]request{
		"program":                 {nil, true},
		"typed or bookmark":       {fetch("none", "navigate", "document"), true},
		"own link or reload":      {fetch("same-origin", "navigate", "document"), true},
		"own refresh":             {append(fetch("same-origin", "cors", "empty"), withHeader("HX-Request", "true")), true},
		"own, with Origin":        {[]option{withHeader("Origin", "http://localhost:8443")}, true},
		"own, proxy with HTTPS":   {[]option{withHeader("Origin", "https://localhost:8443")}, true},
		"fetch without Sec-Fetch": {[]option{withHeader("Origin", "https://example.com")}, false},
		"another port":            {[]option{withHeader("Origin", "http://localhost:3000")}, false},
		"no origin":               {[]option{withHeader("Origin", "null")}, false},
		"only Sec-Fetch-Site":     {[]option{withHeader("Sec-Fetch-Site", "cross-site")}, false},
	}
	for _, site := range []string{"none", "same-origin", "cross-site", "same-site"} {
		for _, purpose := range []string{"prefetch", "prefetch;prerender"} {
			headers := append(fetch(site, "navigate", "document"), withHeader("Sec-Purpose", purpose))
			requests[site+" "+purpose] = request{headers, site == "same-origin"}
		}
	}
	for _, site := range []string{"cross-site", "same-site"} {
		requests[site+" link or form"] = request{fetch(site, "navigate", "document"), true}
		requests[site+" frame"] = request{fetch(site, "navigate", "iframe"), false}
		requests[site+" image"] = request{fetch(site, "no-cors", "image"), false}
		requests[site+" script"] = request{fetch(site, "no-cors", "script"), false}
		requests[site+" fetch"] = request{fetch(site, "cors", "empty"), false}
	}
	for _, mode := range []string{"none", "optional", "required"} {
		srv, s := setupDashboard(t, mode)
		_, secret := createToken(t, s, store.ScopeRead)
		session := ""
		if mode == "required" {
			session = secret
		}
		for name, r := range requests {
			options := append([]option{withHost("localhost:8443")}, r.headers...)
			check := func(path string, allowed bool, options ...option) {
				t.Helper()
				want := http.StatusForbidden
				if allowed {
					want = http.StatusOK
				}
				if w := visit(srv, http.MethodGet, path, session, "", options...); w.Code != want {
					t.Errorf("%s, %s, %s: expected %d, got %d: %s", mode, path, name, want, w.Code, w.Body)
				}
			}
			for _, path := range []string{"/", "/jobs", "/runners"} {
				check(path, r.allowed, options...)
			}
			if mode == "required" {
				check("/api/v1/jobs", true, append(options, withToken(secret))...)
			} else {
				check("/api/v1/jobs", r.allowed, options...)
				check("/api/v1/metrics", r.allowed, options...)
			}
			for _, path := range []string{"/health", "/api/v1/health", "/signin", "/static/dashboard.js"} {
				if w := visit(srv, http.MethodGet, path, "", "", options...); w.Code == http.StatusForbidden {
					t.Errorf("%s, %s, %s: expected it to be allowed", mode, path, name)
				}
			}
		}
	}
}

// A form of another website opens a page like a link, but must not change anything.
func TestOrigin_Forms(t *testing.T) {
	for _, mode := range []string{"none", "optional"} {
		srv, _ := setupDashboard(t, mode)
		for _, site := range []string{"cross-site", "same-site"} {
			form := []option{withHost("localhost:8443"), withHeader("Sec-Fetch-Site", site), withHeader("Sec-Fetch-Mode", "navigate"), withHeader("Sec-Fetch-Dest", "document")}
			for _, path := range []string{disablePath, "/pools/test-pool/disable"} {
				checkStatus(t, visit(srv, http.MethodPost, path, "", "", form...), http.StatusForbidden, "")
			}
		}
		checkEnabled(t, srv, true)
	}
}

func TestOrigin_Host(t *testing.T) {
	srv, _ := setupOrigin(t, "optional")
	check := func(host string, status int) {
		t.Helper()
		if w := request(srv, http.MethodGet, "/api/v1/runners", withHost(host)); w.Code != status {
			t.Errorf("%q: expected %d, got %d: %s", host, status, w.Code, w.Body)
		}
	}

	for _, host := range []string{"localhost", "localhost:8443", "LOCALHOST:8443", "127.0.0.1:8443", "[::1]:8443", "[::1]", "192.0.2.1", "arvm.localhost"} {
		check(host, http.StatusOK)
	}
	for _, host := range []string{"runner-host:8443", "localhost.example.com", "127.0.0.1.example.com", "notlocalhost", ""} {
		check(host, http.StatusForbidden)
	}

	srv.cfg.AllowedHosts = []string{"runner-host", "Arvm.Example.com"}
	for _, host := range []string{"Runner-Host:8443", "runner-host", "arvm.example.com"} {
		check(host, http.StatusOK)
	}
	for _, host := range []string{"other-host", "a.runner-host", "runner-host.example.com", "example.com"} {
		check(host, http.StatusForbidden)
	}

	srv.cfg.AllowedHosts = nil
	srv.cfg.TLS.Enabled = true
	check("runner-host", http.StatusOK)
}

func TestOrigin_Messages(t *testing.T) {
	for _, tt := range []struct{ mode, host, website string }{
		{
			"optional",
			"Requests without a token must use an IP address, localhost or a name in api.allowed_hosts",
			"Requests from other websites need a token",
		},
		{
			"none",
			"Requests must use an IP address, localhost or a name in api.allowed_hosts",
			"Requests from other websites are not allowed",
		},
	} {
		srv, _ := setupOrigin(t, tt.mode)
		for want, o := range map[string]option{
			tt.host:    withHost("runner-host"),
			tt.website: withHeader("Sec-Fetch-Site", "cross-site"),
		} {
			w := request(srv, http.MethodPost, disablePath, o)
			checkError(t, w, http.StatusForbidden)
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body["error"] != want {
				t.Errorf("%s: expected %q, got %q", tt.mode, want, body["error"])
			}
		}
	}
}

func TestOrigin_Dashboard(t *testing.T) {
	host := withHost("runner-host")
	sameOrigin := []option{host, crossSite, withHeader("Origin", "http://runner-host")}
	const disable = "/pools/test-pool/disable"

	for _, mode := range []string{"optional", "none"} {
		t.Run(mode, func(t *testing.T) {
			srv, s := setupDashboard(t, mode)
			_, write := createToken(t, s, store.ScopeWrite)
			revoked, _ := revokedAndExpired(t, s)

			for _, secret := range []string{"", revoked} {
				w := visit(srv, http.MethodGet, "/pools", secret, "", host)
				checkStatus(t, w, http.StatusForbidden, "")
				checkBody(t, w, "a name in api.allowed_hosts", `<a class="btn btn-primary" href="/signin">Sign in</a>`)
				checkNoBody(t, w, "test-pool")
			}
			w := visit(srv, http.MethodGet, "/pools", "", "", host, asHTMX)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Header().Get("HX-Trigger"), "api.allowed_hosts") || w.Body.Len() != 0 {
				t.Errorf("Expected 403 with a flash message and no body, got %d, %v, %q", w.Code, w.Header(), w.Body)
			}
			checkStatus(t, visit(srv, http.MethodPost, disable, "", "", sameOrigin...), http.StatusForbidden, "")
			checkEnabled(t, srv, true)

			for _, path := range []string{"/signin", "/static/css/theme.css"} {
				checkStatus(t, visit(srv, http.MethodGet, path, "", "", host), http.StatusOK, "")
			}
			checkStatus(t, visit(srv, http.MethodGet, "/tokens", "", "", host), http.StatusSeeOther, "/signin")
			w = visit(srv, http.MethodPost, "/signin", "", "token="+write, sameOrigin...)
			checkStatus(t, w, http.StatusSeeOther, "/")

			checkStatus(t, visit(srv, http.MethodGet, "/pools", write, "", host), http.StatusOK, "")
			checkStatus(t, visit(srv, http.MethodPost, disable, write, "", sameOrigin...), http.StatusSeeOther, "/pools")
			checkEnabled(t, srv, false)

			w = visit(srv, http.MethodPost, "/signout", write, "", sameOrigin...)
			checkStatus(t, w, http.StatusSeeOther, "/signin")
			checkCleared(t, w)

			srv.cfg.AllowedHosts = []string{"runner-host"}
			checkStatus(t, visit(srv, http.MethodGet, "/pools", "", "", host), http.StatusOK, "")
			srv.cfg.AllowedHosts = nil
			srv.cfg.TLS.Enabled = true
			checkStatus(t, visit(srv, http.MethodGet, "/pools", "", "", host), http.StatusOK, "")
		})
	}

	srv, _ := setupDashboard(t, "required")
	checkStatus(t, visit(srv, http.MethodGet, "/pools", "", "", host), http.StatusSeeOther, "/signin")
}
