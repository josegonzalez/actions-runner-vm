package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReady(t *testing.T) {
	for _, tt := range []struct {
		status      int // 0 for a closed port
		want, fails bool
	}{
		{http.StatusOK, true, false},
		{http.StatusServiceUnavailable, false, false},
		{http.StatusInternalServerError, false, true},
		{http.StatusNotFound, false, true}, // An older server
		{0, false, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/ready" {
				t.Errorf("Unexpected path %s", r.URL.Path)
			}
			w.WriteHeader(tt.status)
		}))
		url := srv.URL
		if tt.status == 0 {
			url = "http://127.0.0.1:1" // Nothing listens there
		}
		got, err := New(url, "").Ready(context.Background())
		srv.Close()
		if got != tt.want || (err != nil) != tt.fails {
			t.Errorf("%d: expected %t and an error: %t, got %t and %v", tt.status, tt.want, tt.fails, got, err)
		}
	}
}
