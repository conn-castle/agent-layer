// Package quietflag parses the persistent quiet flag before Cobra runs.
package quietflag

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/conn-castle/agent-layer/internal/messages"
)

// Parse reports the value of a valid quiet flag. A malformed assignment
// returns valid=false and an error for commands that parse their own flags.
func Parse(arg string) (enabled, valid bool, err error) {
	name, value, assigned := strings.Cut(arg, "=")
	if name != "--quiet" && name != "-q" {
		return false, false, nil
	}
	if !assigned {
		return true, true, nil
	}
	enabled, err = strconv.ParseBool(value)
	if err != nil {
		return false, false, fmt.Errorf(messages.QuietInvalidFmt, value)
	}
	return enabled, true, nil
}

// Strip removes quiet flags before "--" and rejects malformed assignments.
func Strip(args []string) ([]string, error) {
	var out []string
	for i, arg := range args {
		if arg == "--" {
			return append(out, args[i:]...), nil
		}
		_, valid, err := Parse(arg)
		if err != nil {
			return nil, err
		}
		if !valid {
			out = append(out, arg)
		}
	}
	return out, nil
}
