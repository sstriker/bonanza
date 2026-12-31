package credentials

import (
	"net"
	"strings"

	grpc_pb "github.com/buildbarn/bb-storage/pkg/proto/configuration/grpc"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// IsLoopbackHost returns true if a host name refers to the local
// machine, meaning that traffic to it never leaves it.
func IsLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// CheckServerTransportSecurity returns an error if a gRPC server of the
// credential service accepts connections without TLS or ALTS, other
// than on UNIX sockets and loopback addresses, as credentials and
// grants are sent over these connections. The same holds for relays,
// as they forward calls.
func CheckServerTransportSecurity(configuration *grpc_pb.ServerConfiguration) error {
	for i, relay := range configuration.GetRelays() {
		if err := CheckClientTransportSecurity(relay.GetEndpoint()); err != nil {
			return util.StatusWrapf(err, "Invalid relay at index %d", i)
		}
	}
	switch configuration.GetTransportSecurity().(type) {
	case *grpc_pb.ServerConfiguration_Tls, *grpc_pb.ServerConfiguration_Alts:
		return nil
	case nil:
	default:
		return status.Errorf(codes.InvalidArgument, "Unknown transport security %T", configuration.GetTransportSecurity())
	}
	for _, listenAddress := range configuration.GetListenAddresses() {
		host, _, err := net.SplitHostPort(listenAddress)
		if err != nil || !IsLoopbackHost(host) {
			return status.Errorf(codes.InvalidArgument, "Listen address %#v does not use TLS, while credentials and grants are sent over it", listenAddress)
		}
	}
	// Whether these are UNIX sockets can't be told from the
	// configuration.
	if len(configuration.GetListenFileDescriptors()) > 0 || len(configuration.GetListenLaunchdSocketNames()) > 0 {
		return status.Error(codes.InvalidArgument, "Listen file descriptors and launchd sockets do not use TLS, while credentials and grants are sent over them")
	}
	return nil
}

// CheckClientTransportSecurity returns an error if a gRPC client of the
// credential service connects without TLS to a host other than a
// loopback address, or through a proxy, as credentials and grants are
// sent over the connection. UNIX sockets are permitted.
func CheckClientTransportSecurity(configuration *grpc_pb.ClientConfiguration) error {
	if configuration.GetTls() != nil {
		return nil
	}
	if proxyURL := configuration.GetProxyUrl(); proxyURL != "" {
		return status.Errorf(codes.InvalidArgument, "Proxy %#v does not use TLS, while credentials and grants are sent over it", proxyURL)
	}
	address := configuration.GetAddress()
	if strings.HasPrefix(address, "unix:") {
		return nil
	}
	host, _, err := net.SplitHostPort(strings.TrimPrefix(address, "dns:///"))
	if err != nil || !IsLoopbackHost(host) {
		return status.Errorf(codes.InvalidArgument, "Address %#v does not use TLS, while credentials and grants are sent over it", address)
	}
	return nil
}
