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

// Strip returns a copy of argv without valid quiet flags, preserving the executable,
// malformed arguments and everything from the first "--" onward.
func Strip(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	out := make([]string, 1, len(argv))
	out[0] = argv[0]
	for i, arg := range argv[1:] {
		if arg == "--" {
			return append(out, argv[i+1:]...)
		}
		if _, valid, _ := Parse(arg); !valid {
			out = append(out, arg)
		}
	}
	return out
}
