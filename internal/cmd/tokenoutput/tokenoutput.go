// Package tokenoutput prints new API tokens, which cannot be shown again.
package tokenoutput

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Prepare must be called before a token is created. It returns an error if nobody
// would see a token written to out. Go replaces a closed standard output with the
// null device, where writing always works. If out is a pipe that its reader closes
// later, Write returns an error, instead of Go ending the program without a message.
func Prepare(out io.Writer) error {
	file, ok := out.(*os.File)
	if !ok {
		return nil
	}
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("no token was created, since it could not be printed: %w", err)
	}
	if null, err := os.Stat(os.DevNull); err == nil && os.SameFile(info, null) {
		return errors.New("no token was created, since nobody would see it: the standard output is closed or discarded")
	}
	signal.Ignore(syscall.SIGPIPE)
	return nil
}

// Write prints a token. Without secret, it only prints the ID. The end can be
// zero.
func Write(out io.Writer, id, secret string, end time.Time) error {
	text := fmt.Sprintf("Token ID: %s\n", id)
	if secret != "" {
		text += fmt.Sprintf("Token: %s\n", secret)
		if !end.IsZero() {
			text += fmt.Sprintf("Expires: %s\n", end.UTC().Format(time.RFC3339))
		}
		text += "Save this token - it will not be shown again.\n"
	}
	if _, err := io.WriteString(out, text); err != nil {
		return fmt.Errorf("failed to print the new token: %w; it exists, so revoke it by its ID %s with arvmctl token revoke", err, id)
	}
	return nil
}
