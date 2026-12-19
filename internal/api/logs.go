package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
)

// followWriteTimeout limits how long a client that follows logs may take to
// receive new output.
const followWriteTimeout = 30 * time.Second

// logsPath is the route of a runner's logs.
const logsPath = "/api/v1/runners/{id}/logs"

// followsLogs reports whether a request for logs wants to follow them.
func followsLogs(r *http.Request) bool {
	follow, _ := strconv.ParseBool(r.URL.Query().Get("follow"))
	return follow
}

func (s *Server) handleGetRunnerLogs(w http.ResponseWriter, r *http.Request) {
	id := mux.Vars(r)["id"]
	if followsLogs(r) {
		s.followRunnerLogs(w, r, id)
		return
	}

	logs, err := s.runnerMgr.GetLogs(r.Context(), id)
	if err != nil {
		s.writeLogsError(w, err)
		return
	}
	setLogHeaders(w)
	io.WriteString(w, logs)
}

// followRunnerLogs sends logs until the runner is gone, the client disconnects
// or the server shuts down.
func (s *Server) followRunnerLogs(w http.ResponseWriter, r *http.Request, id string) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.closing, cancel)()

	// The server's timeouts cover whole requests, so replace them. An expired
	// read deadline would look like a client that disconnected.
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Time{})
	rc.SetWriteDeadline(time.Time{})

	started := false
	err := s.runnerMgr.FollowLogs(ctx, id, func(text string) error {
		if !started {
			started = true
			setLogHeaders(w)
			w.WriteHeader(http.StatusOK)
		}
		rc.SetWriteDeadline(time.Now().Add(followWriteTimeout))
		if _, err := io.WriteString(w, text); err != nil {
			return err
		}
		if err := rc.Flush(); err != nil {
			return err
		}
		return ignoreUnsupported(rc.SetWriteDeadline(time.Time{}))
	})
	if err == nil || ctx.Err() != nil {
		return
	}
	if !started {
		s.writeLogsError(w, err)
		return
	}
	s.log.Warn().Err(err).Str("runner", id).Msg("Stopped sending runner logs")
}

func ignoreUnsupported(err error) error {
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

// setLogHeaders declares plain text. Jobs control parts of the logs, so browsers
// must not interpret them as anything else.
func setLogHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func (s *Server) writeLogsError(w http.ResponseWriter, err error) {
	if errors.Is(err, runner.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Runner not found")
		return
	}
	s.writeError(w, http.StatusInternalServerError, err.Error())
}
