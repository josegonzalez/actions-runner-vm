package logging

import (
	"bytes"
	"io"
	"log"
)

// unsolicited starts a message of net/http about data that a server sent after the
// end of an answer. The rest of the message quotes that data, which can be a part of
// the answer with a secret, if the server got its length wrong.
var unsolicited = []byte("Unsolicited response received on idle HTTP channel")

// FilterStandardLogger keeps the content of answers out of the messages that Go's
// own packages write with the standard logger.
func FilterStandardLogger() {
	log.SetOutput(standardFilter{log.Writer()})
}

type standardFilter struct{ out io.Writer }

func (f standardFilter) Write(p []byte) (int, error) {
	line := p
	if i := bytes.Index(p, unsolicited); i >= 0 {
		line = append(bytes.Clone(p[:i+len(unsolicited)]), '\n')
	}
	if _, err := f.out.Write(line); err != nil {
		return 0, err
	}
	return len(p), nil
}
