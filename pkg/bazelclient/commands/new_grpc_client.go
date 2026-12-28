package commands

import (
	"errors"
	"fmt"
	"net/url"
	"time"

	"bonanza.build/pkg/bazelclient/credentialhelper"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/security/advancedtls"
)

// NewGRPCClient creates a gRPC client for an endpoint that was provided
// on the command line using flags such as --remote_cache and
// --remote_executor. The headers returned by the credential helper
// configured for the endpoint are attached to every call.
func NewGRPCClient(endpoint string, credentialHelpers *credentialhelper.Provider) (*grpc.ClientConn, error) {
	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}

	var target string
	var clientCredentials credentials.TransportCredentials
	switch scheme := endpointURL.Scheme; scheme {
	case "grpc":
		target = endpointURL.Host
		clientCredentials = insecure.NewCredentials()
	case "grpcs":
		target = endpointURL.Host
		clientCredentials, err = advancedtls.NewClientCreds(&advancedtls.Options{})
		if err != nil {
			return nil, fmt.Errorf("failed to create TLS client credentials: %w", err)
		}
	case "unix":
		target = endpoint
		clientCredentials = insecure.NewCredentials()
	default:
		return nil, errors.New("scheme is not supported")
	}

	// By default, gRPC may wait up to two minutes before attempting to
	// reconnect. Reconnect more frequently than that, as schedulers
	// only permit clients to reattach to actions for a short amount of
	// time.
	backoffConfig := backoff.DefaultConfig
	backoffConfig.MaxDelay = 5 * time.Second
	return grpc.NewClient(
		target,
		grpc.WithTransportCredentials(clientCredentials),
		grpc.WithPerRPCCredentials(credentialhelper.NewGRPCCredentials(credentialHelpers, endpointURL)),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoffConfig,
			// gRPC's default, which would otherwise be
			// replaced by zero.
			MinConnectTimeout: 20 * time.Second,
		}),
	)
}
