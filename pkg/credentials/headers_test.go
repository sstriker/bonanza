package credentials_test

import (
	"net/http"
	"testing"

	"bonanza.build/pkg/credentials"
	credentials_pb "bonanza.build/pkg/proto/credentials"

	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestHeaders(t *testing.T) {
	// Header names are canonicalized, and headers with the same
	// name are merged.
	headers, err := credentials.HeadersFromProto([]*credentials_pb.Header{
		credentials_pb.Header_builder{Name: "authorization", Values: []string{"Bearer a"}}.Build(),
		credentials_pb.Header_builder{Name: "X-Extra", Values: []string{"1", "2"}}.Build(),
		credentials_pb.Header_builder{Name: "Authorization", Values: []string{"Bearer b"}}.Build(),
	})
	require.NoError(t, err)
	require.Equal(t, http.Header{
		"Authorization": {"Bearer a", "Bearer b"},
		"X-Extra":       {"1", "2"},
	}, headers)

	// Converting back yields headers sorted by name.
	messages := credentials.HeadersToProto(headers)
	require.Len(t, messages, 2)
	testutil.RequireEqualProto(t, credentials_pb.Header_builder{Name: "Authorization", Values: []string{"Bearer a", "Bearer b"}}.Build(), messages[0])
	testutil.RequireEqualProto(t, credentials_pb.Header_builder{Name: "X-Extra", Values: []string{"1", "2"}}.Build(), messages[1])

	// Headers that net/http would refuse to send are rejected.
	_, err = credentials.HeadersFromProto([]*credentials_pb.Header{
		credentials_pb.Header_builder{Name: "Bad Name", Values: []string{"a"}}.Build(),
	})
	testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid header name \"Bad Name\""), err)
	_, err = credentials.HeadersFromProto([]*credentials_pb.Header{
		credentials_pb.Header_builder{Name: "Authorization", Values: []string{"Bearer a\r\nX-Injected: b"}}.Build(),
	})
	testutil.RequireEqualStatus(t, status.Error(codes.InvalidArgument, "Invalid value of header \"Authorization\""), err)
}
