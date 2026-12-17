package credentials_test

import (
	"testing"

	"bonanza.build/pkg/credentials"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCanonicalHostPatterns(t *testing.T) {
	patterns, err := credentials.CanonicalHostPatterns([]string{"GitHub.com", "*.Example.com"})
	require.NoError(t, err)
	require.Equal(t, []string{"github.com", "*.example.com"}, patterns)

	_, err = credentials.CanonicalHostPatterns([]string{"*.pyp\u0130.org"})
	require.Equal(t, status.Error(codes.InvalidArgument, "Host name \"*.pyp\u0130.org\" contains non-ASCII characters"), err)
}
