package analysis

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetLogTail(t *testing.T) {
	require.Empty(t, getLogTail(nil))
	require.Empty(t, getLogTail([]byte("\n")))
	require.Equal(t, "a.c:1: error\ncompilation terminated.", getLogTail([]byte("a.c:1: error\ncompilation terminated.\n")))
	require.Equal(t, "caf\uFFFD", getLogTail([]byte("caf\xe9")))

	// Only the last lines of large logs should be returned.
	line := strings.Repeat("x", 99) + "\n"
	require.Equal(
		t,
		"[...]\n"+strings.Repeat(line, 81)+"last",
		getLogTail([]byte(strings.Repeat(line, 1000)+"last")),
	)
	require.Equal(
		t,
		"[...]\n"+strings.Repeat("y", 1<<13),
		getLogTail([]byte(strings.Repeat("y", 1<<14))),
	)
}
