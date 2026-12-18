package types

import (
	"context"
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
