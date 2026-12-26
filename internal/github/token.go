package github

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

// errNoToken means that an answer has no installation token that can be used.
var errNoToken error = &detailError{"GitHub sent no installation token", errInvalidAnswer}

// tokenTransport refuses answers without an installation token. ghinstallation
// would keep an empty one, or an old one with a new date, since it only checks the
// date. After an error, it asks again for the next request.
type tokenTransport struct {
	next http.RoundTripper // Limits the size of answers
}

func (t *tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	isToken := endpointName(r) == "access_token"
	resp, err := t.next.RoundTrip(r)
	if err != nil || !isToken || resp.StatusCode/100 != 2 {
		return resp, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if data, err = checkToken(data); err != nil {
		return nil, err
	}
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(data)), int64(len(data))
	return resp, nil
}

// checkToken returns the token and the date of an answer. Nothing else of it is
// needed, and what ghinstallation keeps is exactly what was checked.
func checkToken(answer []byte) ([]byte, error) {
	var got struct {
		Token     any       `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if len(bytes.TrimSpace(answer)) == 0 {
		return nil, errNoToken
	}
	if err := json.Unmarshal(answer, &got); err != nil {
		return nil, invalidAnswer(err)
	}
	// Other characters could not be sent in a header, or would change the token
	token, _ := got.Token.(string)
	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, errNoToken
	}
	return json.Marshal(map[string]any{"token": token, "expires_at": got.ExpiresAt})
}
