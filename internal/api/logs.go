package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/gorilla/mux"
	"github.com/josegonzalez/actions-runner-vm/internal/dashboard"
	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/runner"
)

// logsPath is the route of a runner's logs.
const logsPath = "/api/v1/runners/{id}/logs"

// followPaths are the routes that follow logs when asked to.
var followPaths = map[string]bool{
	logsPath:                 true,
	dashboard.FollowLogsPath: true,
}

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
	dashboard.SetLogHeaders(w)
	io.WriteString(w, logs)
}

// followRunnerLogs sends logs until the runner is gone, the client disconnects
// or the server shuts down.
func (s *Server) followRunnerLogs(w http.ResponseWriter, r *http.Request, id string) {
	runnerMgr := s.runnerMgr
	dashboard.FollowLogs(r.Context(), s.closing, w,
		func(ctx context.Context, emit func(string) error) error {
			return runnerMgr.FollowLogs(ctx, id, emit)
		},
		s.writeLogsError,
		&logging.Logger{Logger: s.log.With().Str("runner", id).Logger()},
	)
}

func (s *Server) writeLogsError(w http.ResponseWriter, err error) {
	if errors.Is(err, runner.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "Runner not found")
		return
	}
	s.writeError(w, http.StatusInternalServerError, err.Error())
}
