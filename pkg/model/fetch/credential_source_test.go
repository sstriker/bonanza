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
)

// recordingCredentialsClient is a client of the credential service that
// records the requests it receives, and hands out a fixed header.
type recordingCredentialsClient struct {
	credentials_pb.CredentialsClient

	requests []*credentials_pb.GetCredentialsRequest
}

func (c *recordingCredentialsClient) GetCredentials(ctx context.Context, request *credentials_pb.GetCredentialsRequest, opts ...grpc.CallOption) (*credentials_pb.GetCredentialsResponse, error) {
	c.requests = append(c.requests, request)
	return credentials_pb.GetCredentialsResponse_builder{
		Headers: []*credentials_pb.Header{
			credentials_pb.Header_builder{Name: "Authorization", Values: []string{"Bearer token"}}.Build(),
		},
	}.Build(), nil
}

func TestGRPCCredentialSource(t *testing.T) {
	client := &recordingCredentialsClient{}
	credentials := fetch.NewGRPCCredentialSource(client, []byte("grant"), []string{"github.com"})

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
