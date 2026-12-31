package dashboard

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
)

// followWriteTimeout limits how long a client that follows logs may take to
// receive new output.
const followWriteTimeout = 30 * time.Second

// FollowLogs sends the logs that follow passes to emit, until follow returns,
// the client disconnects or closing ends. onError answers when follow fails
// before anything was sent. log should name the runner.
func FollowLogs(
	ctx, closing context.Context,
	w http.ResponseWriter,
	follow func(ctx context.Context, emit func(string) error) error,
	onError func(http.ResponseWriter, error),
	log *logging.Logger,
) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(closing, cancel)()

	// The server's timeouts cover whole requests, so replace them. An expired
	// read deadline would look like a client that disconnected. Not every writer has
	// deadlines, and writing shows if the connection is closed.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})

	started := false
	err := follow(ctx, func(text string) error {
		if !started {
			started = true
			SetLogHeaders(w)
			w.WriteHeader(http.StatusOK)
		}
		_ = rc.SetWriteDeadline(time.Now().Add(followWriteTimeout))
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
		onError(w, err)
		return
	}
	log.Warn().Err(err).Msg("Stopped sending runner logs")
}

func ignoreUnsupported(err error) error {
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

// SetLogHeaders declares plain text. Jobs control parts of the logs, so
// browsers must not interpret them as anything else.
func SetLogHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}
