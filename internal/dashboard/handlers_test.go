package dashboard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"

	"github.com/josegonzalez/actions-runner-vm/internal/config"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/pool"
)

// The pool manager never fails to change a pool today, so no request can cause
// this.
func TestSetPool_Fails(t *testing.T) {
	d, err := New(Deps{
		PoolMgr: pool.NewManager([]config.PoolConfig{{Name: "linux"}}, nil, logging.New("error")),
		TLS:     func() bool { return false },
		Mode:    func() string { return "none" },
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"enable", "disable"} {
		want := "Failed to " + verb + " pool linux: disk full"
		post := func(htmx string) *httptest.ResponseRecorder {
			r := mux.SetURLVars(httptest.NewRequest(http.MethodPost, "/pools/linux/"+verb, nil), map[string]string{"name": "linux"})
			r.Header.Set("HX-Request", htmx)
			w := httptest.NewRecorder()
			d.setPool(w, r, func(string) error { return errors.New("disk full") }, verb)
			return w
		}

		w := post("true")
		if got := w.Header().Get("HX-Trigger"); w.Code != http.StatusInternalServerError || got != `{"arvm-flash":"`+want+`"}` || w.Body.Len() != 0 {
			t.Errorf("Expected 500 with only %q, got %d, %s, %q", want, w.Code, got, w.Body)
		}

		w = post("")
		next := httptest.NewRequest(http.MethodGet, "/pools", nil)
		for _, c := range w.Result().Cookies() {
			next.AddCookie(c)
		}
		flashes := d.flasher().Take(httptest.NewRecorder(), next)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/pools" || len(flashes) != 1 || flashes[0] != (Flash{Kind: FlashError, Message: want}) {
			t.Errorf("Expected a redirect with %q, got %d, %v, %v", want, w.Code, w.Header(), flashes)
		}
	}
}
