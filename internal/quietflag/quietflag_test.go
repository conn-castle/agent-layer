package quietflag

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	for arg, want := range map[string][2]bool{ // enabled, valid
		"--quiet": {true, true}, "-q": {true, true}, "--quiet=true": {true, true}, "-q=0": {false, true},
		"--quieter": {}, "-qv": {}, "quiet": {}, "--other=true": {},
	} {
		enabled, valid, err := Parse(arg)
		require.NoError(t, err, arg)
		require.Equal(t, want, [2]bool{enabled, valid}, arg)
	}
}

func TestStrip(t *testing.T) {
	got, err := Strip([]string{"-q", "claude", "--quiet=false", "--model", "x", "--", "--quiet", "-q=bad"})
	require.NoError(t, err)
	require.Equal(t, []string{"claude", "--model", "x", "--", "--quiet", "-q=bad"}, got)

	for _, arg := range []string{"--quiet=maybe", "-q="} {
		_, err := Strip([]string{"claude", arg})
		require.Error(t, err, arg)
	}
}
