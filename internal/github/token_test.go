package github

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

// tokenAPI answers requests for an installation token with body, and others like
// GitHub, which refuses unknown tokens.
type tokenAPI struct {
	body   string
	tokens int      // Requests for a token
	sent   []string // Tokens of other requests
}

func (a *tokenAPI) answer(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/access_tokens") {
		a.tokens++
		return textAnswer(r, 201, a.body), nil
	}
	a.sent = append(a.sent, r.Header.Get("Authorization"))
	if !strings.HasPrefix(a.sent[len(a.sent)-1], "token good") {
		return textAnswer(r, 401, `{"message":"Bad credentials"}`), nil
	}
	return textAnswer(r, 200, `{"id":42,"name":"r1","status":"online"}`), nil
}

func tokenAnswer(token string, lifetime time.Duration) string {
	return fmt.Sprintf(`{"token":%s,"expires_at":%q}`, token, time.Now().Add(lifetime).Format(time.RFC3339))
}

func TestInstallationToken_Refused(t *testing.T) {
	const noToken = "GitHub sent no installation token"
	for name, tt := range map[string]struct{ body, want string }{
		"empty object":       {`{}`, noToken},
		"null":               {`null`, noToken},
		"no content":         {``, noToken},
		"empty token":        {tokenAnswer(`""`, time.Hour), noToken},
		"spaces":             {tokenAnswer(`"  "`, time.Hour), noToken},
		"null as token":      {tokenAnswer(`null`, time.Hour), noToken},
		"number as token":    {tokenAnswer(`5318008`, time.Hour), noToken},
		"object as token":    {tokenAnswer(`{"a":"secret"}`, time.Hour), noToken},
		"token with a break": {tokenAnswer(`"secret\nsecret"`, time.Hour), noToken},
		"other letters":      {tokenAnswer(`"secr\u00e9t"`, time.Hour), noToken},
		"date without token": {`{"expires_at":"2100-01-01T00:00:00Z"}`, noToken},
		"two tokens":         {`{"token":"secret","token":"","expires_at":"2100-01-01T00:00:00Z"}`, noToken},
		"web page":           {`<html>secret</html>`, "GitHub sent an invalid answer"},
		"cut off":            {`{"token":"secret`, "GitHub sent an invalid answer"},
		"list":               {`["secret"]`, "GitHub sent an invalid answer"},
		"invalid date":       {`{"token":"secret","expires_at":"secret"}`, "GitHub sent an invalid answer"},
	} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, first=%v", name, first), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := &tokenAPI{body: tokenAnswer(`"good-old"`, time.Hour)}
					c := (&redirectedAPI{}).clientWith(t, a.answer)
					if !first {
						if _, err := c.GetRunner(t.Context(), 42); err != nil {
							t.Fatal(err)
						}
						time.Sleep(2 * time.Hour)
					}

					a.body, a.tokens, a.sent = tt.body, 0, nil
					for range 2 {
						_, err := c.GetRunner(t.Context(), 42)
						wantNoSecret(t, err)
						var request *url.Error
						if strings.Count(err.Error(), "https://") != 1 || !strings.HasSuffix(err.Error(), ": "+tt.want) || strings.Contains(err.Error(), "5318008") || !errors.Is(err, errInvalidAnswer) || !errors.As(err, &request) {
							t.Errorf("Expected %q, got %v", tt.want, err)
						}
						if errors.Is(err, errNoToken) != (tt.want == noToken) {
							t.Errorf("Unexpected kind of error %v", err)
						}
					}
					if a.tokens != 2 || len(a.sent) != 0 {
						t.Errorf("Expected a request for a token each time and no other, got %d and %q", a.tokens, a.sent)
					}

					a.body = tokenAnswer(`"good-new"`, time.Hour)
					if _, err := c.GetRunner(t.Context(), 42); err != nil || len(a.sent) != 1 || a.sent[0] != "token good-new" {
						t.Errorf("Expected the next request to work with the new token, got %q and %v", a.sent, err)
					}
				})
			})
		}
	}
}

// GitHub does not know the installation, for example since its ID is wrong.
func TestInstallationToken_NotFound(t *testing.T) {
	c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/access_tokens") {
			resp := textAnswer(r, 404, `{"message":"Not Found"}`)
			resp.Status = "404 Not Found" // As the real client sets it
			return resp, nil
		}
		t.Errorf("Expected only a request for a token, got %s", r.URL)
		return textAnswer(r, 200, `{}`), nil
	})
	_, err := c.GetRunner(t.Context(), 42)
	if err == nil || !strings.Contains(err.Error(), "404") || errors.Is(err, errInvalidAnswer) {
		t.Errorf("Expected the status in the error, got %v", err)
	}
}

func TestInstallationToken_Kept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &tokenAPI{body: strings.Replace(tokenAnswer(`"good"`, time.Hour), "{", `{"permissions":5,`, 1)}
		c := (&redirectedAPI{}).clientWith(t, a.answer)
		for range 3 {
			if connection, err := c.RunnerConnection(t.Context(), "r1", 42); err != nil || connection != types.ConnectionOnline {
				t.Fatalf("Expected an answer, got %q and %v", connection, err)
			}
		}
		if a.tokens != 1 || len(a.sent) != 3 {
			t.Errorf("Expected one request for a token, got %d for %d others", a.tokens, len(a.sent))
		}
		time.Sleep(time.Hour)
		if _, err := c.GetRunner(t.Context(), 42); err != nil || a.tokens != 2 {
			t.Errorf("Expected another token after the end of the first, got %d and %v", a.tokens, err)
		}
	})
}

// failingBody fails after its content.
type failingBody struct {
	io.Reader
	err error
}

func (b failingBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		err = b.err
	}
	return n, err
}

func TestInstallationToken_BrokenConnection(t *testing.T) {
	errBroken := errors.New("broken")
	c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
		resp := textAnswer(r, 201, "")
		resp.Body = io.NopCloser(failingBody{strings.NewReader(`{"token":"secret"`), errBroken})
		return resp, nil
	})
	_, err := c.GetRunner(t.Context(), 42)
	wantNoSecret(t, err)
	if !errors.Is(err, errBroken) || errors.Is(err, errInvalidAnswer) {
		t.Errorf("Expected the error of the connection, got %v", err)
	}
}

// The error of an answer that cannot be read says which request it was for.
func TestInvalidAnswer_NamesRequest(t *testing.T) {
	const runners = "GET https://api.github.com/orgs/o/actions/runners/"
	for name, tt := range map[string]struct {
		call func(c *Client) error
		want string
	}{
		"runner":  {func(c *Client) error { _, err := c.RunnerConnection(t.Context(), "r1", 42); return err }, runners + "42"},
		"version": {func(c *Client) error { _, err := c.runnerVersionEnd(t.Context(), "2.300.0"); return err }, runners + "deprecations/2.300.0"},
	} {
		for _, body := range []string{`<html>secret`, `{"id":"secret","runtime_deprecates_at":["secret"]}`, `{"name":"secret`, `["secret"]`} {
			for _, redirect := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, redirect=%v", name, body, redirect), func(t *testing.T) {
					c := (&redirectedAPI{}).clientWith(t, func(r *http.Request) (*http.Response, error) {
						if strings.HasSuffix(r.URL.Path, "/access_tokens") {
							return nil, nil
						}
						if redirect && r.URL.Path != "/moved" {
							resp := textAnswer(r, 307, "")
							resp.Header.Set("Location", "/moved?sig=secret")
							return resp, nil
						}
						return textAnswer(r, 200, body), nil
					})
					err := tt.call(c)
					wantNoSecret(t, err)
					if !strings.HasSuffix(err.Error(), tt.want+": GitHub sent an invalid answer") || !errors.Is(err, errInvalidAnswer) || !cannotRead(err) {
						t.Errorf("Expected %q and the cause, got %v", tt.want, err)
					}
				})
			}
		}
	}

	// A crash of a library counts too
	c := (&redirectedAPI{}).clientWith(t, func(*http.Request) (*http.Response, error) { panic("no field") })
	if _, err := c.GetRunner(t.Context(), 42); err == nil || err.Error() != runners+"42: GitHub sent an invalid answer: no field" || !errors.Is(markRESTUnavailable(err), types.ErrProviderUnavailable) {
		t.Errorf("Expected the request and that others would fail too, got %v", err)
	}
}
