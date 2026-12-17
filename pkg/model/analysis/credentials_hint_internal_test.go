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

	t.Run("Refused", func(t *testing.T) {
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.Unauthenticated, "Failed to download file \"https://pkg.example.org/a.tar.gz\": Received HTTP response \"401 Unauthorized\". The credentials of the build for pkg.example.org were refused"),
			addCredentialsHint(err, []string{"pkg.example.org"}, []string{"pkg.example.org"}),
		)
	})
}
