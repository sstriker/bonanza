package commands

import (
	"errors"
	"fmt"
	"net/url"
	"time"

	"bonanza.build/pkg/bazelclient/credentialhelper"

	grpc_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/grpc"
	tls_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/tls"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/security/advancedtls"
)

// NewGRPCClientConfiguration converts an endpoint that was provided on
// the command line using flags such as --remote_cache to a gRPC client
// configuration message, so that it can be embedded into configuration
// files of other tools.
func NewGRPCClientConfiguration(endpoint string) (*grpc_pb.ClientConfiguration, error) {
	target, useTLS, err := parseEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	clientConfiguration := &grpc_pb.ClientConfiguration{Address: target}
	if useTLS {
		clientConfiguration.Tls = &tls_pb.ClientConfiguration{}
	}
	return clientConfiguration, nil
}

// parseEndpoint returns the gRPC target corresponding to an endpoint,
// and whether TLS should be used to connect to it.
func parseEndpoint(endpoint string) (string, bool, error) {
	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		return "", false, fmt.Errorf("invalid URL: %w", err)
	}
	switch endpointURL.Scheme {
	case "grpc":
		return endpointURL.Host, false, nil
	case "grpcs":
		return endpointURL.Host, true, nil
	case "unix":
		return endpoint, false, nil
	default:
		return "", false, errors.New("scheme is not supported")
	}
}

// NewGRPCClient creates a gRPC client for an endpoint that was provided
// on the command line using flags such as --remote_cache and
// --remote_executor. The headers returned by the credential helper
// configured for the endpoint are attached to every call, as long as
// they are not sent in plain text over the network.
func NewGRPCClient(endpoint string, credentialHelpers *credentialhelper.Provider) (*grpc.ClientConn, error) {
	configuration, err := NewGRPCClientConfiguration(endpoint)
	if err != nil {
		return nil, err
	}
	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	return NewGRPCClientFromConfiguration(
		configuration,
		grpc.WithPerRPCCredentials(credentialhelper.NewGRPCCredentials(credentialHelpers, endpointURL)),
	)
}

// NewGRPCClientFromConfiguration creates a gRPC client from a
// configuration message that was returned by
// NewGRPCClientConfiguration(). Options that can't be expressed in the
// configuration message, such as per-RPC credentials, may be provided
// separately.
func NewGRPCClientFromConfiguration(configuration *grpc_pb.ClientConfiguration, options ...grpc.DialOption) (*grpc.ClientConn, error) {
	clientCredentials := insecure.NewCredentials()
	if configuration.Tls != nil {
		var err error
		clientCredentials, err = advancedtls.NewClientCreds(&advancedtls.Options{})
		if err != nil {
			return nil, fmt.Errorf("failed to create TLS client credentials: %w", err)
		}
	}

	// By default, gRPC may wait up to two minutes before attempting to
	// reconnect. Reconnect more frequently than that, as schedulers
	// only permit clients to reattach to actions for a short amount of
	// time.
	backoffConfig := backoff.DefaultConfig
	backoffConfig.MaxDelay = 5 * time.Second
	return grpc.NewClient(
		configuration.Address,
		append([]grpc.DialOption{
			grpc.WithTransportCredentials(clientCredentials),
			grpc.WithConnectParams(grpc.ConnectParams{
				Backoff: backoffConfig,
				// gRPC's default, which would otherwise be
				// replaced by zero.
				MinConnectTimeout: 20 * time.Second,
			}),
		}, options...)...,
	)
}
