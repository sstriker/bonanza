package credentials_test

import (
	"testing"

	"bonanza.build/pkg/credentials"

	grpc_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/grpc"
	tls_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/tls"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCheckServerTransportSecurity(t *testing.T) {
	// UNIX sockets, loopback addresses and TLS are permitted.
	require.NoError(t, credentials.CheckServerTransportSecurity(&grpc_pb.ServerConfiguration{
		ListenPaths:     []string{"/run/bonanza_credential_service.sock"},
		ListenAddresses: []string{"localhost:8990", "127.0.0.1:8991", "[::1]:8992"},
	}))
	require.NoError(t, credentials.CheckServerTransportSecurity(&grpc_pb.ServerConfiguration{
		ListenAddresses:   []string{":8990"},
		TransportSecurity: &grpc_pb.ServerConfiguration_Tls{Tls: &tls_pb.ServerConfiguration{}},
	}))

	// Credentials must not be sent in plain text over the network.
	testutil.RequireEqualStatus(
		t,
		status.Error(codes.InvalidArgument, "Listen address \":8990\" does not use TLS, while credentials and grants are sent over it"),
		credentials.CheckServerTransportSecurity(&grpc_pb.ServerConfiguration{
			ListenAddresses: []string{":8990"},
		}),
	)

	// Inherited sockets may be TCP sockets.
	for _, configuration := range []*grpc_pb.ServerConfiguration{
		{ListenFileDescriptors: []uint32{3}},
		{ListenLaunchdSocketNames: []string{"Listeners"}},
	} {
		testutil.RequireEqualStatus(
			t,
			status.Error(codes.InvalidArgument, "Listen file descriptors and launchd sockets do not use TLS, while credentials and grants are sent over them"),
			credentials.CheckServerTransportSecurity(configuration),
		)
	}

	// Relays forward calls, also if the server uses TLS.
	testutil.RequireEqualStatus(
		t,
		status.Error(codes.InvalidArgument, "Invalid relay at index 0: Address \"credentials.example.com:8990\" does not use TLS, while credentials and grants are sent over it"),
		credentials.CheckServerTransportSecurity(&grpc_pb.ServerConfiguration{
			ListenAddresses:   []string{":8990"},
			TransportSecurity: &grpc_pb.ServerConfiguration_Tls{Tls: &tls_pb.ServerConfiguration{}},
			Relays: []*grpc_pb.ServerRelayConfiguration{{
				Endpoint: &grpc_pb.ClientConfiguration{Address: "credentials.example.com:8990"},
			}},
		}),
	)
}

func TestCheckClientTransportSecurity(t *testing.T) {
	for _, address := range []string{"unix:///run/bonanza_credential_service.sock", "localhost:8990", "dns:///127.0.0.1:8990"} {
		require.NoError(t, credentials.CheckClientTransportSecurity(&grpc_pb.ClientConfiguration{Address: address}))
	}
	require.NoError(t, credentials.CheckClientTransportSecurity(&grpc_pb.ClientConfiguration{
		Address: "credentials.example.com:443",
		Tls:     &tls_pb.ClientConfiguration{},
	}))

	testutil.RequireEqualStatus(
		t,
		status.Error(codes.InvalidArgument, "Address \"credentials.example.com:8990\" does not use TLS, while credentials and grants are sent over it"),
		credentials.CheckClientTransportSecurity(&grpc_pb.ClientConfiguration{
			Address: "credentials.example.com:8990",
		}),
	)

	// A proxy would receive the connection in plain text, even if
	// the address is a loopback address.
	testutil.RequireEqualStatus(
		t,
		status.Error(codes.InvalidArgument, "Proxy \"http://proxy.example.com:3128\" does not use TLS, while credentials and grants are sent over it"),
		credentials.CheckClientTransportSecurity(&grpc_pb.ClientConfiguration{
			Address:  "localhost:8990",
			ProxyUrl: "http://proxy.example.com:3128",
		}),
	)
}
