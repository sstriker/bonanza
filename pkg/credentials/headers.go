package credentials

import (
	"maps"
	"net/http"
	"slices"

	credentials_pb "bonanza.build/pkg/proto/credentials"

	"golang.org/x/net/http/httpguts"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// HeadersFromProto converts HTTP headers contained in messages of the
// Credentials service to an http.Header. Header names are
// canonicalized. Headers that net/http would refuse to send are
// rejected, so that they are reported where they are provided instead
// of failing requests that use them.
func HeadersFromProto(headers []*credentials_pb.Header) (http.Header, error) {
	result := http.Header{}
	for _, header := range headers {
		name := header.GetName()
		if !httpguts.ValidHeaderFieldName(name) {
			return nil, status.Errorf(codes.InvalidArgument, "Invalid header name %#v", name)
		}
		for _, value := range header.GetValues() {
			if !httpguts.ValidHeaderFieldValue(value) {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid value of header %#v", name)
			}
			result.Add(name, value)
		}
	}
	return result, nil
}

// HeadersToProto converts an http.Header to HTTP headers contained in
// messages of the Credentials service, sorted by name.
func HeadersToProto(headers http.Header) []*credentials_pb.Header {
	result := make([]*credentials_pb.Header, 0, len(headers))
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		result = append(result, credentials_pb.Header_builder{
			Name:   name,
			Values: headers[name],
		}.Build())
	}
	return result
}
