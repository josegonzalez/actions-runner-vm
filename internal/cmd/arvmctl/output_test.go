package arvmctl

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestJSONOutput checks every command that prints JSON from the server.
func TestJSONOutput(t *testing.T) {
	const (
		name    = "a\u007fb\u009b31m\\\u202ec é 日本語 👩\u200d💻 \U0001f600"
		printed = `"a\u007fb\u009b31m\\\u202ec é 日本語 👩` + "\u200d" + `💻 😀"`
	)
	// As a server sends it, with the characters themselves.
	quoted, err := json.Marshal(name)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		run    func(*cobra.Command, []string) error
		args   []string
		answer string
		fields []string
	}{
		{"runner list", runRunnerList, nil, `[{"name":NAME,"error_message":NAME}]`, []string{"name", "error_message"}},
		{"job list", runJobList, nil, `[{"job_name":NAME,"workflow":NAME,"labels":[NAME]}]`, []string{"job_name", "workflow", "labels"}},
		{"pool list", runPoolList, nil, `[{"name":NAME,"labels":[NAME]}]`, []string{"name", "labels"}},
		{"pool status", runPoolStatus, []string{"p"}, `{"name":NAME}`, []string{"name"}},
		{"token list", runTokenList, nil, `[{"name":NAME}]`, []string{"name"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, strings.ReplaceAll(tt.answer, "NAME", string(quoted)))
			}))
			defer server.Close()
			oldURL := serverURL
			serverURL = server.URL
			defer func() { serverURL = oldURL }()

			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetContext(context.Background())
			cmd.SetOut(&out)
			if err := tt.run(cmd, tt.args); err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if got := strings.Count(out.String(), printed); got != len(tt.fields) {
				t.Errorf("Expected %s %d times, got %s", printed, len(tt.fields), out.String())
			}
			if strings.ContainsAny(out.String(), "\u007f\u009b\u202e") {
				t.Errorf("Expected no control characters, got %q", out.String())
			}

			var got map[string]any
			if strings.HasPrefix(tt.answer, "[") {
				var list []map[string]any
				if err := json.Unmarshal(out.Bytes(), &list); err != nil || len(list) != 1 {
					t.Fatalf("Expected a list with one entry, got %q, %v", out.String(), err)
				}
				got = list[0]
			} else if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("Expected JSON, got %q: %v", out.String(), err)
			}
			for _, field := range tt.fields {
				value := got[field]
				if list, ok := value.([]any); ok && len(list) == 1 {
					value = list[0]
				}
				if value != name {
					t.Errorf("Expected %s %q, got %q", field, name, value)
				}
			}
		})
	}
}
