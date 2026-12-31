package chime

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGrokHookDocument(t *testing.T) {
	managed := string(GrokHookDocument())
	command, err := json.Marshal(GrokHookCommand)
	require.NoError(t, err)
	require.JSONEq(t, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":`+string(command)+`,"timeout":5}]}]}}`, managed)

	require.True(t, IsGrokHookDocument([]byte(managed)))
	require.True(t, IsGrokHookDocument([]byte(strings.ReplaceAll(managed, "\n", "\r\n\t"))))
	for name, lookalike := range map[string]string{
		"empty":         "",
		"trailing data": managed + "{}",
		"edited value":  strings.Replace(managed, `"timeout": 5`, `"timeout": 6`, 1),
		"added key":     strings.Replace(managed, `"timeout": 5`, `"timeout": 5, "user": true`, 1),
		"duplicate key": strings.Replace(managed, `"timeout": 5`, `"timeout": 9, "timeout": 5`, 1),
	} {
		require.NotEqual(t, managed, lookalike, name)
		require.False(t, IsGrokHookDocument([]byte(lookalike)), name)
	}
}
