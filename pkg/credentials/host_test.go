package credentials_test

import (
	"testing"

	"bonanza.build/pkg/credentials"

	"github.com/stretchr/testify/require"
)

func TestCanonicalHost(t *testing.T) {
	host, ok := credentials.CanonicalHost("GitHub.com")
	require.True(t, ok)
	require.Equal(t, "github.com", host)

	// Go lower-cases "İ" to "i", while net/http connects to
	// "xn--pypi-twc.org". Credentials for pypi.org must not be
	// sent there.
	_, ok = credentials.CanonicalHost("pyp\u0130.org")
	require.False(t, ok)
}
