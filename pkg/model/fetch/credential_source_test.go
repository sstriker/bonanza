package fetch_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"bonanza.build/pkg/model/fetch"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// recordingCredentialsClient is a client of the credential service that
// records the requests it receives, and hands out a fixed
// Authorization header.
type recordingCredentialsClient struct {
	credentials_pb.CredentialsClient

	authorization string
	requests      []*credentials_pb.GetCredentialsRequest
}

func (c *recordingCredentialsClient) GetCredentials(ctx context.Context, request *credentials_pb.GetCredentialsRequest, opts ...grpc.CallOption) (*credentials_pb.GetCredentialsResponse, error) {
	c.requests = append(c.requests, request)
	return credentials_pb.GetCredentialsResponse_builder{
		Headers: []*credentials_pb.Header{
			credentials_pb.Header_builder{Name: "Authorization", Values: []string{c.authorization}}.Build(),
		},
	}.Build(), nil
}

func TestGRPCCredentialSource(t *testing.T) {
	client := &recordingCredentialsClient{authorization: "Bearer token"}
	credentials, err := fetch.NewGRPCCredentialSourceFactory(client).NewCredentialSource([]byte("grant"), []string{"github.com"})
	require.NoError(t, err)

	t.Run("ListedHost", func(t *testing.T) {
		// Only the scheme and host are sent to the credential
		// service. Host names are case insensitive.
		headers, err := credentials.GetCredentials(context.Background(), &url.URL{Scheme: "https", User: url.UserPassword("user", "secret"), Host: "GitHub.com:443", Path: "/acme/app.tar.gz"})
		require.NoError(t, err)
		require.Equal(t, http.Header{"Authorization": {"Bearer token"}}, headers)
		require.Len(t, client.requests, 1)
		testutil.RequireEqualProto(t, credentials_pb.GetCredentialsRequest_builder{
			Grant: []byte("grant"),
			Uri:   "https://github.com/",
		}.Build(), client.requests[0])
	})

	t.Run("InvalidHeader", func(t *testing.T) {
		// Credentials that net/http would refuse to send fail
		// the request.
		credentials, err := fetch.NewGRPCCredentialSourceFactory(&recordingCredentialsClient{authorization: "Bearer a\nb"}).NewCredentialSource([]byte("grant"), []string{"github.com"})
		require.NoError(t, err)
		_, err = credentials.GetCredentials(context.Background(), &url.URL{Scheme: "https", Host: "github.com", Path: "/a"})
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid value of header \"Authorization\""), err)
	})

	t.Run("InvalidHosts", func(t *testing.T) {
		// Hosts are listed by the builder in canonical form.
		// Anything else indicates a bug.
		_, err := fetch.NewGRPCCredentialSourceFactory(client).NewCredentialSource([]byte("grant"), []string{"GitHub.com"})
		testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid credential hosts: Host \"GitHub.com\" is not a lower case ASCII host name"), err)
	})

	t.Run("NoGrant", func(t *testing.T) {
		// Fetches of builds that don't carry a grant are sent
		// without credentials.
		credentials, err := fetch.NewGRPCCredentialSourceFactory(client).NewCredentialSource(nil, nil)
		require.NoError(t, err)
		require.Equal(t, fetch.EmptyCredentialSource, credentials)
	})

	t.Run("NonASCIIHost", func(t *testing.T) {
		// "İ" lower-cases to "i", but net/http connects to
		// "xn--github-qyd.com" instead. Credentials for
		// github.com must not be sent there.
		requests := len(client.requests)
		headers, err := credentials.GetCredentials(context.Background(), &url.URL{Scheme: "https", Host: "g\u0130thub.com", Path: "/a"})
		require.NoError(t, err)
		require.Empty(t, headers)
		require.Len(t, client.requests, requests)
	})

	t.Run("OtherHost", func(t *testing.T) {
		// The result of the fetch does not depend on the access
		// to other hosts, such as the targets of redirects.
		// Requests to them are sent without credentials.
		headers, err := credentials.GetCredentials(context.Background(), &url.URL{Scheme: "https", Host: "objects.githubusercontent.com", Path: "/a"})
		require.NoError(t, err)
		require.Empty(t, headers)
		require.Len(t, client.requests, 1)
	})
}
