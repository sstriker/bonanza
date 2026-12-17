package analysis

import (
	"testing"

	"github.com/buildbarn/bb-storage/pkg/testutil"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAddCredentialsHint(t *testing.T) {
	err := status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\"")

	t.Run("NoAccess", func(t *testing.T) {
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\". The build has no credentials for pkg.example.org. Provide --credential_host=pkg.example.org, or if it was provided, see the warning of the client for why the credential service refused it"),
			addCredentialsHint(err, []string{"pkg.example.org"}, nil),
		)
	})

	t.Run("Mirrors", func(t *testing.T) {
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\". The build has no credentials for mirror.example.org, pkg.example.org. Provide --credential_host for those that require them, or if they were provided, see the warnings of the client for why the credential service refused them"),
			addCredentialsHint(err, []string{"mirror.example.org", "pkg.example.org"}, nil),
		)
	})

	t.Run("Access", func(t *testing.T) {
		// The response came from a host for which the build
		// has no credentials, as fetchers fail the execution if
		// the credentials of the build are rejected.
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\". The build has no credentials for mirror.example.org. Provide --credential_host=mirror.example.org, or if it was provided, see the warning of the client for why the credential service refused it"),
			addCredentialsHint(err, []string{"mirror.example.org", "pkg.example.org"}, []string{"pkg.example.org"}),
		)
	})
}
