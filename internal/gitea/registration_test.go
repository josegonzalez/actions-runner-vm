package gitea

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const (
	tokenRequest    = "POST /api/v1/orgs/org1/actions/runners/registration-token"
	registerRequest = "POST " + registerPath
	deleteRequest   = "DELETE /api/v1/orgs/org1/actions/runners/42"
	runnersRequest  = "GET /api/v1/orgs/org1/actions/runners"

	registeredRunner = `{"runner":{"id":"42","uuid":"u-1","token":"runnertoken","name":"r","labels":["linux","x64"],"ephemeral":true}}`
)

func tokenResponse() http.HandlerFunc {
	return respond(http.StatusOK, `{"token":"`+testRegistrationToken+`"}`)
}

func TestRegister(t *testing.T) {
	for name, response := range map[string]string{
		"id as a string": registeredRunner,
		"id as a number": strings.Replace(registeredRunner, `"42"`, `42`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitea(t, map[string]http.HandlerFunc{
				tokenRequest: tokenResponse(),
				registerRequest: func(w http.ResponseWriter, r *http.Request) {
					var got map[string]any
					if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
						t.Error(err)
					}
					want := map[string]any{"name": "r", "token": testRegistrationToken, "labels": []any{"linux", "x64"}, "ephemeral": true}
					if !reflect.DeepEqual(got, want) {
						t.Errorf("Expected request %v, got %v", want, got)
					}
					if got := r.Header.Get("Content-Type"); got != "application/json" {
						t.Errorf("Expected JSON, got %q", got)
					}
					respond(http.StatusOK, response)(w, r)
				},
			})

			got, err := testClient(t, f.URL+"/").Register(t.Context(), "r", []string{"linux", "x64"})
			if err != nil {
				t.Fatal(err)
			}
			if got.ID != 42 || got.Name != "r" || got.Token != "runnertoken" {
				t.Errorf("Unexpected registration %+v", got)
			}
			want := `{
  "id": 42,
  "uuid": "u-1",
  "name": "r",
  "token": "runnertoken",
  "address": "` + f.URL + `",
  "labels": [
    "linux:host",
    "x64:host"
  ],
  "ephemeral": true
}
`
			if string(got.File) != want {
				t.Errorf("Expected .runner file %s, got %s", want, got.File)
			}
			f.checkRequests(t, tokenRequest, registerRequest)
		})
	}
}

// TestRegisterUnusable checks that a runner that arvm cannot use does not stay
// in Gitea.
func TestRegisterUnusable(t *testing.T) {
	const (
		missingEphemeral = `{"runner":{"id":"42","uuid":"u-1","token":"runnertoken","name":"r"}}`
		notEphemeral     = `{"runner":{"id":"42","uuid":"u-1","token":"runnertoken","name":"r","ephemeral":false}}`
		noCredentials    = `{"runner":{"id":"42","name":"r","ephemeral":true}}`
		sharedToken      = `{"runner":{"id":"42","uuid":"u-1","token":"` + testRegistrationToken + `","name":"r","ephemeral":true}}`
	)
	deleted := respond(http.StatusNoContent, "")
	for _, tt := range []struct {
		name, response string
		deletion       http.HandlerFunc
		want           []string
	}{
		{"ephemeral false", notEphemeral, deleted, []string{MinimumVersion}},
		{"ephemeral missing", missingEphemeral, deleted, []string{MinimumVersion}},
		{"deletion fails", notEphemeral, respond(http.StatusInternalServerError, `{"message":"runnertoken `+testRegistrationToken+` `+testToken+`"}`),
			[]string{MinimumVersion, "failed to delete Gitea runner 42"}},
		{"no credentials", noCredentials, deleted, []string{"invalid response"}},
		{"registration token", sharedToken, deleted, []string{"invalid response"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeGitea(t, map[string]http.HandlerFunc{
				tokenRequest:    tokenResponse(),
				registerRequest: respond(http.StatusOK, tt.response),
				deleteRequest:   tt.deletion,
			})
			registration, err := testClient(t, f.URL).Register(t.Context(), "r", []string{"linux"})
			if err == nil {
				t.Fatalf("Expected an error, got %+v", registration)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Expected an error with %q, got %v", want, err)
				}
			}
			for _, secret := range []string{"runnertoken", testRegistrationToken, testToken} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("Expected an error without tokens, got %v", err)
				}
			}
			f.checkRequests(t, tokenRequest, registerRequest, deleteRequest)
		})
	}
}

// TestRegisterLost checks what happens to a runner that Gitea may have created
// although its answer did not arrive.
func TestRegisterLost(t *testing.T) {
	const mayExist = "a runner with this name may be left in Gitea"
	lost := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	runners := func(entries string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			// The runner is on the second page
			list := `{"id":1,"name":"other","ephemeral":true,"status":"offline"}`
			switch r.URL.Query().Get("page") {
			case "1":
			case "2":
				list = entries
			default:
				list = ""
			}
			respond(http.StatusOK, `{"runners":[`+list+`]}`)(w, r)
		}
	}
	for _, tt := range []struct {
		name             string
		register, list   http.HandlerFunc
		deleted, warning bool
	}{
		{"created", lost, runners(`{"id":42,"name":"r","ephemeral":true,"status":"offline"}`), true, false},
		{"created with an invalid answer", respond(http.StatusOK, "{}"), runners(`{"id":42,"name":"r","ephemeral":true,"status":"offline"}`), true, false},
		{"two with the name", lost, runners(`{"id":42,"name":"r","ephemeral":true,"status":"offline"},{"id":43,"name":"r","ephemeral":true,"status":"offline"}`), false, true},
		{"already connected", lost, runners(`{"id":42,"name":"r","ephemeral":true,"status":"online"}`), false, true},
		{"not ephemeral", lost, runners(`{"id":42,"name":"r","ephemeral":false,"status":"offline"}`), false, true},
		{"not in the list yet", lost, runners(""), false, true},
		{"list fails", lost, respond(http.StatusInternalServerError, ""), false, true},
		{"refused", respond(http.StatusInternalServerError, `{"code":"unknown","message":"runner registration token not found"}`), runners(""), false, false},
		{"proxy times out", respond(http.StatusGatewayTimeout, "<html>"), runners(""), false, true},
		{"proxy times out with json", respond(http.StatusBadGateway, `{"message":"upstream timed out"}`), runners(""), false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeGitea(t, map[string]http.HandlerFunc{
				tokenRequest:    tokenResponse(),
				registerRequest: tt.register,
				runnersRequest:  tt.list,
				deleteRequest:   respond(http.StatusNoContent, ""),
			})
			_, err := testClient(t, f.URL).Register(t.Context(), "r", []string{"linux"})
			if err == nil {
				t.Fatal("Expected an error")
			}
			if got := strings.Contains(err.Error(), mayExist); got != tt.warning {
				t.Errorf("Expected the warning to be %v, got %v", tt.warning, err)
			}
			if got := f.requested(deleteRequest); got != tt.deleted {
				t.Errorf("Expected the deletion to be %v, got %v", tt.deleted, got)
			}
		})
	}
}

func TestPrintRegistration(t *testing.T) {
	registration := Registration{ID: 42, Name: "name-r", Token: "runnertoken", File: []byte(`{"token":"runnertoken"}`)}
	checkPrint(t, registration, "name-r", "runnertoken", string(registration.File))
	checkPrint(t, &registration, "name-r", "runnertoken", string(registration.File))
	type holder struct {
		Name         string
		registration *Registration
	}
	for _, format := range []string{"%v", "%+v", "%#v"} {
		if text := fmt.Sprintf(format, holder{"name-h", &registration}); strings.Contains(text, "runnertoken") {
			t.Errorf("Expected no token in %q", text)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestRegisterCanceled checks that a shutdown cannot hide the ID of a runner
// that Gitea may have created, while it does stop a registration before that.
func TestRegisterCanceled(t *testing.T) {
	for _, during := range []string{tokenRequest, registerRequest} {
		t.Run(during, func(t *testing.T) {
			f := newFakeGitea(t, map[string]http.HandlerFunc{
				tokenRequest:    tokenResponse(),
				registerRequest: respond(http.StatusOK, registeredRunner),
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := testClient(t, f.URL)
			c.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method+" "+r.URL.Path == during {
					cancel()
				}
				if err := r.Context().Err(); err != nil {
					return nil, err
				}
				if _, ok := r.Context().Deadline(); !ok {
					t.Errorf("Expected a time limit for %s", r.URL.Path)
				}
				return http.DefaultTransport.RoundTrip(r)
			})

			registration, err := c.Register(ctx, "r", []string{"linux"})
			if during == tokenRequest {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("Expected the registration to be canceled, got %v", err)
				}
				f.checkRequests(t)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if registration.ID != 42 {
				t.Errorf("Expected runner 42, got %+v", registration)
			}
		})
	}
}

func TestJITConfigurer(t *testing.T) {
	f := newFakeGitea(t, map[string]http.HandlerFunc{tokenRequest: tokenResponse(), registerRequest: respond(http.StatusOK, registeredRunner)})
	jit, err := testClient(t, f.URL).JITConfigurer([]string{"linux"})(t.Context(), "r")
	if err != nil {
		t.Fatal(err)
	}
	if jit.RunnerID != 42 || !strings.Contains(jit.Encoded, `"token": "runnertoken"`) || len(jit.Secrets) != 1 || jit.Secrets[0] != "runnertoken" {
		t.Errorf("Unexpected config with the ID %d", jit.RunnerID)
	}
	if strings.Contains(jit.Encoded, testRegistrationToken) || strings.Contains(jit.Encoded, testToken) {
		t.Error("Expected only the runner's own token")
	}

	f = newFakeGitea(t, nil)
	if jit, err := testClient(t, f.URL).JITConfigurer([]string{"linux"})(t.Context(), "r"); err == nil || jit != nil {
		t.Errorf("Expected an error, got %v", err)
	}
}
