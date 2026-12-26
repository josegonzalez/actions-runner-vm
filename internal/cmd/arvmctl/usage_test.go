package arvmctl

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestUsage(t *testing.T) {
	const answer = `{"since":"2026-11-25T09:00:00Z","covered_since":"2026-12-01T09:00:00Z","usage":[` +
		`{"repository":"o/r","pool":"linux","jobs":4,"unknown":1,"minutes":3.5,"billed_minutes":4,"cost":0},` +
		`{"repository":"","pool":"other","jobs":1,"unknown":1,"minutes":0,"billed_minutes":0}]}`
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Path + "?" + r.URL.RawQuery
		_, _ = io.WriteString(w, answer)
	}))
	defer server.Close()
	oldURL := serverURL
	serverURL, usagePool = server.URL, "linux"
	defer func() { serverURL, usagePool, usageSince = oldURL, "", "30d" }()

	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := runUsage(cmd, nil); err != nil {
		t.Fatal(err)
	}
	if want := "/api/v1/usage?pool=linux&since=720h0m0s"; query != want {
		t.Errorf("Expected a request for %s, got %s", want, query)
	}
	var got, want any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(answer), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Expected the answer of the server, got %s", &out)
	}

	usageSince = "-1h"
	if err := runUsage(cmd, nil); err == nil || !strings.Contains(err.Error(), "invalid --since") {
		t.Errorf("Expected an invalid --since error, got %v", err)
	}
}
