package chime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGrokHookDocument(t *testing.T) {
	const start = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + GrokHookCommand + `","timeout":`
	const end = `}]}]}}`
	const hook = start + "5" + end
	managed := GrokHookDocument()
	require.JSONEq(t, hook, string(managed))
	require.True(t, IsGrokHookDocument(managed))
	require.True(t, IsGrokHookDocument([]byte(start+"\r\n\t5"+end)))
	for _, data := range []string{"", hook + "{}", start + "6" + end,
		start + `5,"user":true` + end, start + `9,"timeout":5` + end} {
		require.False(t, IsGrokHookDocument([]byte(data)), data)
	}
}
