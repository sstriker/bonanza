package credentials_test

import (
	"testing"

	"bonanza.build/pkg/credentials"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

func TestNewHostSet(t *testing.T) {
	// Hosts may be listed in any order.
	hosts, err := credentials.NewHostSet([]string{"github.com", "example.com"})
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"example.com": {}, "github.com": {}}, hosts)

	// Hosts that are not in canonical form, or listed multiple
	// times, indicate a bug in the client.
	for host, message := range map[string]string{
		"GitHub.com":    "Host \"GitHub.com\" is not a lower case ASCII host name",
		"pyp\u0130.org": "Host \"pyp\u0130.org\" is not a lower case ASCII host name",
		"":              "Host \"\" is not a lower case ASCII host name",
	} {
		_, err := credentials.NewHostSet([]string{host})
		require.Equal(t, status.Error(codes.InvalidArgument, message), err)
	}
	_, err = credentials.NewHostSet([]string{"github.com", "github.com"})
	require.Equal(t, status.Error(codes.InvalidArgument, "Host \"github.com\" is listed multiple times"), err)
}
