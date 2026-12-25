// Package duration parses the durations that arvmctl and the API accept.
package duration

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Day is the length of the d unit.
const Day = 24 * time.Hour

// Parse parses a Go duration such as "90m" or "1h30m", which may also use
// a d unit of 24 hours, alone or combined with other units, such as "7d" or
// "1d12h". Negative durations are rejected.
func Parse(s string) (time.Duration, error) {
	invalid := fmt.Errorf("invalid duration %q", s)
	if strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("invalid duration %q: must not be negative", s)
	}
	rest := strings.TrimPrefix(s, "+")
	if rest == "" {
		return 0, invalid
	}

	var days float64
	var other strings.Builder
	for rest != "" {
		i := strings.IndexFunc(rest, func(r rune) bool { return r != '.' && (r < '0' || r > '9') })
		if i == 0 {
			return 0, invalid
		}
		if i < 0 {
			i = len(rest)
		}
		number := rest[:i]
		rest = rest[i:]
		j := strings.IndexFunc(rest, func(r rune) bool { return r == '.' || (r >= '0' && r <= '9') })
		if j < 0 {
			j = len(rest)
		}
		unit := rest[:j]
		rest = rest[j:]

		if unit != "d" {
			other.WriteString(number + unit)
			continue
		}
		n, err := strconv.ParseFloat(number, 64)
		if err != nil {
			return 0, invalid
		}
		days += n
	}

	var d time.Duration
	if other.Len() > 0 {
		var err error
		if d, err = time.ParseDuration(other.String()); err != nil {
			return 0, invalid
		}
	}
	dayLength := days * float64(Day)
	if dayLength >= float64(math.MaxInt64-d) {
		return 0, fmt.Errorf("invalid duration %q: too long", s)
	}
	return d + time.Duration(dayLength), nil
}

// ParseLifetime parses how long something is valid, which must be above zero.
// An empty string means that it has no end, for which it returns 0.
func ParseLifetime(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := Parse(s)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid duration %q: must be above zero", s)
	}
	return d, nil
}
