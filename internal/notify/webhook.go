package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"

	"github.com/josegonzalez/actions-runner-vm/pkg/version"
)

// sendLimit is how long one request to a webhook may take.
const sendLimit = 10 * time.Second

// Send posts a text to a webhook, in the format of Slack. The address can be a secret, and
// so can its host. Go's errors contain both, so the error only says what kind it is.
func Send(ctx context.Context, address, text string) error {
	return post(ctx, address, text, sendLimit)
}

func post(ctx context.Context, address, text string, limit time.Duration) error {
	body, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(limited, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return errors.New("the address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "arvm/"+version.Version)

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableKeepAlives = true
	transport.MaxResponseHeaderBytes = 64 << 10
	client := &http.Client{
		Transport: transport,
		// Another address would get the message, and could be any
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.New(kindOf(err, limit))
	}
	_ = resp.Body.Close() // It says nothing that matters, and can be long
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return fmt.Errorf("the answer was a redirect (status %d), which arvm does not follow", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return fmt.Errorf("the answer had status %d", resp.StatusCode)
	}
	return nil
}

// kindOf describes an error of a request without any text from it.
func kindOf(err error, limit time.Duration) string {
	var timeout net.Error
	var op *net.OpError
	var dns *net.DNSError
	var certificate *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout():
		return fmt.Sprintf("there was no answer within %s", limit)
	case errors.As(err, &op) && op.Op == "proxyconnect":
		return "the connection to the proxy failed"
	case errors.As(err, &dns):
		return "the name of the host could not be looked up"
	case errors.As(err, &certificate):
		return "the certificate of the host is not valid"
	case errors.Is(err, http.ErrSchemeMismatch):
		return "the host does not answer with HTTPS"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "the host refused the connection"
	}
	return "the connection failed"
}
