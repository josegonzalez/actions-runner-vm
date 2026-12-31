package arvm

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/mattn/go-isatty"
)

// hasTerminal reports whether someone can read and answer a question. Tests
// replace it.
var hasTerminal = func() bool {
	return isatty.IsTerminal(os.Stdin.Fd()) && isatty.IsTerminal(os.Stdout.Fd())
}

// prompt asks before a command deletes something.
type prompt struct {
	in       io.Reader
	out      io.Writer
	terminal bool // Whether someone can read and answer a question
	yes      bool // Whether to go on without a question
}

// approve prints the summary and asks for a yes, unless yes is set. Without a terminal,
// its error ends with the hint.
func (p prompt) approve(summary, hint string) (bool, error) {
	if p.yes {
		fmt.Fprintf(p.out, "\n%s\n", summary)
		return true, nil
	}
	if !p.terminal {
		return false, errors.New("nothing was deleted, since there is no terminal to confirm it: " + hint)
	}
	if !confirm(p.in, p.out, summary) {
		fmt.Fprintln(p.out, "Nothing was deleted")
		return false, nil
	}
	return true, nil
}

// confirm asks a question. Only y and yes count as a yes, and only if the question could be
// shown.
func confirm(in io.Reader, out io.Writer, question string) bool {
	if _, err := fmt.Fprintf(out, "\n%s [y/N] ", question); err != nil {
		return false
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil {
		// Without a line break, the answer was not confirmed
		fmt.Fprintln(out)
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

// count returns a number with a noun.
func count(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}

// maxTextLength limits how many characters of a text from elsewhere are printed.
const maxTextLength = 500

// printable shortens a text and cleans it like cleanText.
func printable(s string) string {
	if text := []rune(s); len(text) > maxTextLength {
		return cleanText(string(text[:maxTextLength])) + "..."
	}
	return cleanText(s)
}

// cleanText replaces characters that could control a terminal or break a table.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, s)
}
