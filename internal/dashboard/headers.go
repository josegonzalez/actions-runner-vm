package dashboard

import "net/http"

// ContentSecurityPolicy is the policy of every UI page. Scripts, styles,
// fonts and requests come only from the server itself, with no inline
// script or style, eval or plugins; images may also be data: URIs, which
// Bootstrap's and the theme's stylesheets use for icons and textures. No
// other site may frame a page, and forms may only post back to the server.
const ContentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self'; " +
	"img-src 'self' data:; " +
	"font-src 'self'; " +
	"connect-src 'self'; " +
	"form-action 'self'; " +
	"frame-ancestors 'none'; " +
	"base-uri 'none'; " +
	"object-src 'none'"

// PageHeaders sets the security and caching headers of UI pages. It is the
// one place they are set: every page and error page goes through it.
type PageHeaders struct {
	// Secure is set when the server serves HTTPS. Browsers
	// ignore Cross-Origin-Opener-Policy on other origins, and report it
	// as an error on every page, so it is only sent then.
	Secure bool
}

// Set sets the page headers. Pages are never stored by browsers or shared
// caches, since every page shows who is signed in.
func (p PageHeaders) Set(h http.Header) {
	h.Set("Content-Security-Policy", ContentSecurityPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	if p.Secure {
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
	} else {
		h.Del("Cross-Origin-Opener-Policy")
	}
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
	h.Set("Cache-Control", "no-store")
	h.Del("Expires")
	h.Del("Last-Modified")
}

// Middleware sets the page headers on every response.
func (p PageHeaders) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.Set(w.Header())
		next.ServeHTTP(w, r)
	})
}
