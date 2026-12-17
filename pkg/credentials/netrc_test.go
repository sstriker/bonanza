package credentials_test

import (
	"net/http"
	"testing"

	"bonanza.build/pkg/credentials"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseNetrc(t *testing.T) {
	t.Run("Empty", func(t *testing.T) {
		netrc, err := credentials.ParseNetrc(nil)
		require.NoError(t, err)
		require.Equal(t, &credentials.Netrc{Machines: map[string]http.Header{}}, netrc)
		_, ok := netrc.GetHeaders("example.com")
		require.False(t, ok)
	})

	t.Run("Entries", func(t *testing.T) {
		netrc, err := credentials.ParseNetrc([]byte(`
machine example.com login alice password secret
machine git.example.com
  login bob
  account ignored
  password hunter2

macdef init
cd /pub
machine skipped.example.com login eve password inside-macro

default login anonymous password anonymous
`))
		require.NoError(t, err)
		require.Equal(t, &credentials.Netrc{
			Machines: map[string]http.Header{
				"example.com": {
					"Authorization": {"Basic YWxpY2U6c2VjcmV0"},
				},
				"git.example.com": {
					"Authorization": {"Basic Ym9iOmh1bnRlcjI="},
				},
			},
			Default: http.Header{
				"Authorization": {"Basic YW5vbnltb3VzOmFub255bW91cw=="},
			},
		}, netrc)

		// Like Bazel, the default entry applies to hosts without
		// a machine entry.
		headers, ok := netrc.GetHeaders("example.com")
		require.True(t, ok)
		require.Equal(t, http.Header{"Authorization": {"Basic YWxpY2U6c2VjcmV0"}}, headers)
		headers, ok = netrc.GetHeaders("other.example.com")
		require.True(t, ok)
		require.Equal(t, http.Header{"Authorization": {"Basic YW5vbnltb3VzOmFub255bW91cw=="}}, headers)
	})

	t.Run("MachineWithoutHost", func(t *testing.T) {
		_, err := credentials.ParseNetrc([]byte("machine"))
		require.Equal(t, status.Error(codes.InvalidArgument, "Keyword \"machine\" is not followed by a host name"), err)
	})

	t.Run("NonASCIIHost", func(t *testing.T) {
		// Entries for hosts that can never receive credentials
		// are ignored, while the other entries are still used.
		// The login and password of an ignored entry must not
		// be attributed to the entry before it.
		netrc, err := credentials.ParseNetrc([]byte("machine github.com login bob password token\nmachine pyp\u0130.org login alice password secret\n"))
		require.NoError(t, err)
		require.Equal(t, &credentials.Netrc{
			Machines: map[string]http.Header{
				"github.com": {"Authorization": {"Basic Ym9iOnRva2Vu"}},
			},
		}, netrc)
	})

	t.Run("UnknownKeyword", func(t *testing.T) {
		_, err := credentials.ParseNetrc([]byte("machine example.com user alice"))
		require.Equal(t, status.Error(codes.InvalidArgument, "Unknown keyword \"user\""), err)
	})
}

func TestNetrcGetHeadersForPolicies(t *testing.T) {
	netrc, err := credentials.ParseNetrc([]byte(`
machine github.com login alice password secret
default login anonymous password anonymous
`))
	require.NoError(t, err)

	// The default entry applies to hosts that policies list by
	// name, while machine entries are always used.
	require.Equal(t, map[string]http.Header{
		"github.com":            {"Authorization": {"Basic YWxpY2U6c2VjcmV0"}},
		"artifacts.example.com": {"Authorization": {"Basic YW5vbnltb3VzOmFub255bW91cw=="}},
	}, netrc.GetHeadersForPolicies([]credentials.HostPolicy{
		{Hosts: []string{"artifacts.example.com", "*.internal.example.com"}},
		{Hosts: []string{"github.com"}},
	}))
}
