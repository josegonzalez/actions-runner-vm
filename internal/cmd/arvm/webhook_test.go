package arvm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWebhookTest(t *testing.T) {
	var bodies []string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.URL.Path+" "+string(data))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	run := func(address string) (string, error) {
		t.Cleanup(func() { webhookTestCmd.SilenceUsage = false })
		path := writeFile(t, doctorConfig+"notifications: {webhook_url: '"+address+"'}\n", t.TempDir(), "config.yaml")
		return execute(t, "webhook", "test", "--config", path)
	}

	out, err := run(srv.URL + "/XXXX")
	if err != nil || out != "The webhook accepted a test message. Look whether it arrived.\n" {
		t.Errorf("Unexpected answer %q, %v", out, err)
	}
	if len(bodies) != 1 || !strings.HasPrefix(bodies[0], `/XXXX {"text":"arvm on `) || !strings.HasSuffix(bodies[0], `:\n- This is a test message."}`) {
		t.Errorf("Expected one message, got %q", bodies)
	}

	status = http.StatusForbidden
	for address, want := range map[string]string{
		srv.URL + "/XXXX":             "failed to send the message: the answer had status 403",
		"":                            "notifications.webhook_url is not set",
		"example.com/XXXX":            "notifications.webhook_url must be a complete address",
		"http://example.invalid/XXXX": "the name of the host could not be looked up",
	} {
		out, err := run(address)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(out+err.Error(), "XXXX") || strings.Contains(out+err.Error(), "example.") {
			t.Errorf("%q: expected %q, got %q, %v", address, want, out, err)
		}
		if warned := strings.Contains(out, "Warning: notifications.webhook_url starts with http://"); warned != strings.Contains(address, "invalid") {
			t.Errorf("%q: unexpected output %q", address, out)
		}
	}
	if len(bodies) != 2 {
		t.Errorf("Expected one more request, got %q", bodies[1:])
	}
}
