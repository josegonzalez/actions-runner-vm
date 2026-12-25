package types

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestJITConfigurer(t *testing.T) {
	var configure JITConfigurer = func(ctx context.Context, name string) (*JITConfig, error) {
		return &JITConfig{RunnerID: 7, Encoded: name}, nil
	}

	jit, err := configure(context.Background(), "runner-1")
	if err != nil {
		t.Fatal(err)
	}
	if jit.RunnerID != 7 || jit.Encoded != "runner-1" {
		t.Errorf("Unexpected config: %+v", jit)
	}
}

func TestPrintJITConfig(t *testing.T) {
	jit := JITConfig{RunnerID: 7, Encoded: "file-secret", Secrets: []string{"token-secret"}}
	data, err := json.Marshal(jit)
	if err != nil {
		t.Fatal(err)
	}
	texts := []string{string(data), fmt.Sprint(jit), fmt.Sprintf("%+v %#v %s %q", jit, jit, jit, jit), fmt.Sprintf("%v %+v %#v %s %q", &jit, &jit, &jit, &jit, &jit)}
	for _, text := range texts {
		if strings.Contains(text, "secret") || !strings.Contains(text, "7") {
			t.Errorf("Expected the ID without secrets, got %s", text)
		}
	}
}
