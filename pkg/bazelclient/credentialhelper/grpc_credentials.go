package credentialhelper

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	bonanza_credentials "bonanza.build/pkg/credentials"

	"google.golang.org/grpc/credentials"
)

// IsTransportPrivate returns true if calls to an endpoint provided on
// the command line are not sent in plain text over the network,
// meaning that they use TLS (grpcs), a UNIX socket (unix), or plain
// gRPC to a loopback address.
func IsTransportPrivate(uri *url.URL) bool {
	switch uri.Scheme {
	case "grpcs", "unix":
		return true
	case "grpc":
		return bonanza_credentials.IsLoopbackHost(uri.Hostname())
	default:
		return false
	}
}

type grpcCredentials struct {
	provider         *Provider
	uri              *url.URL
	transportPrivate bool
}

// NewGRPCCredentials returns gRPC credentials that attach the headers
// obtained from the credential helper for a given endpoint URI to
// every call, like Bazel does for remote caching and execution.
//
// Headers are only sent if IsTransportPrivate() returns true for the
// endpoint. Calls to other endpoints fail if a helper provides headers
// for them.
func NewGRPCCredentials(provider *Provider, uri *url.URL) credentials.PerRPCCredentials {
	return &grpcCredentials{
		provider:         provider,
		uri:              uri,
		transportPrivate: IsTransportPrivate(uri),
	}
}

func (c *grpcCredentials) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	headers, err := c.provider.GetHeaders(ctx, c.uri)
	if err != nil {
		return nil, err
	}
	if len(headers) > 0 && !c.transportPrivate {
		// Unlike Bazel, which also sends them in plain text.
		return nil, fmt.Errorf("credential helper provides headers for %#v, which would be sent in plain text; use grpcs, unix, or grpc to a loopback address", c.uri.String())
	}
	metadata := make(map[string]string, len(headers))
	for name, values := range headers {
		metadata[strings.ToLower(name)] = strings.Join(values, ",")
	}
	return metadata, nil
}

// RequireTransportSecurity returns false, as connections to UNIX
// sockets and loopback addresses don't use TLS. GetRequestMetadata()
// refuses to send headers over other connections without TLS.
func (grpcCredentials) RequireTransportSecurity() bool {
	return false
}
